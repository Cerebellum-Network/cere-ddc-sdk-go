package storage_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/cerebellum-network/cere-ddc-sdk-go/auth"
	"github.com/cerebellum-network/cere-ddc-sdk-go/auth/authtest"
	"github.com/cerebellum-network/cere-ddc-sdk-go/auth/pb"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/cid"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/cnsapi"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/dagapi"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/fileapi"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/storagetest"
)

// answers is a storage node that answers every request with fixed messages.
type answers struct {
	fileapi.UnimplementedFileApiServer
	dagapi.UnimplementedDagApiServer
	record *cnsapi.Record
	node   *dagapi.Node
	cid    []byte
}

type answersCNS struct {
	cnsapi.UnimplementedCnsApiServer
	a *answers
}

func (s answersCNS) Get(context.Context, *cnsapi.GetRequest) (*cnsapi.GetResponse, error) {
	return &cnsapi.GetResponse{Record: s.a.record}, nil
}

func (a *answers) Get(context.Context, *dagapi.GetRequest) (*dagapi.GetResponse, error) {
	return &dagapi.GetResponse{Node: a.node}, nil
}

func (a *answers) Put(context.Context, *dagapi.PutRequest) (*dagapi.PutResponse, error) {
	return &dagapi.PutResponse{Cid: a.cid}, nil
}

func (a *answers) PutRawPiece(stream fileapi.FileApi_PutRawPieceServer) error {
	for {
		if _, err := stream.Recv(); err != nil {
			return stream.SendAndClose(&fileapi.PutRawPieceResponse{Cid: a.cid})
		}
	}
}

func (a *answers) client(t *testing.T, opts ...storage.Option) *storage.Client {
	conn := serve(t, func(s *grpc.Server) {
		fileapi.RegisterFileApiServer(s, a)
		dagapi.RegisterDagApiServer(s, a)
		cnsapi.RegisterCnsApiServer(s, answersCNS{a: a})
	})
	return storage.NewClient(conn, append([]storage.Option{storage.WithToken("token")}, opts...)...)
}

func signedRecord(t *testing.T, signer auth.Signer, name string, raw []byte) *cnsapi.Record {
	t.Helper()
	record := &cnsapi.Record{Cid: raw, Name: name, Ttl: proto.Uint32(60)}
	_, err := auth.SignMessage(signer, record)
	require.NoError(t, err)
	return record
}

// wrappedSigner signs the way polkadot.js wallets do.
func wrappedSigner(s auth.Signer) auth.Signer {
	return auth.NewSigner(s.Algorithm(), s.PublicKey(), func(m []byte) ([]byte, error) {
		return s.Sign([]byte("<Bytes>" + string(m) + "</Bytes>"))
	})
}

type owners struct {
	result auth.LookupResult
	err    error
}

func (o owners) Lookup(context.Context, uint64) (auth.LookupResult, error) { return o.result, o.err }

func TestResolveNameChecksTheRecord(t *testing.T) {
	owner := auth.NewEd25519Signer(authtest.NewKey(t).Priv)
	srOwner, err := auth.NewSr25519Signer([32]byte{7})
	require.NoError(t, err)
	stranger := auth.NewEd25519Signer(authtest.NewKey(t).Priv)
	ownedBy := func(s auth.Signer) storage.Option {
		return storage.WithBucketOwners(owners{result: auth.LookupResult{Owner: s.PublicKey()}})
	}
	delegatedTo := func(s auth.Signer) storage.Option {
		return storage.WithBucketOwners(owners{result: auth.LookupResult{
			Owner: owner.PublicKey(), Delegates: [][]byte{srOwner.PublicKey(), s.PublicKey()},
		}})
	}
	trust := func(s auth.Signer) storage.Option {
		return storage.WithTrustedRecordSigners(func(_ context.Context, ref storage.RecordRef) (bool, error) {
			assert.Equal(t, testBucket, ref.BucketID)
			assert.Equal(t, "agents", ref.Name)
			return bytes.Equal(ref.Signer, s.PublicKey()), nil
		})
	}
	raw, other := sumCID(t, []byte("good")), sumCID(t, []byte("other"))
	good := func(s auth.Signer) *cnsapi.Record { return signedRecord(t, s, "agents", raw) }
	edit := func(r *cnsapi.Record, f func(*cnsapi.Record)) *cnsapi.Record { f(r); return r }

	for name, tc := range map[string]struct {
		record *cnsapi.Record
		opts   []storage.Option
		reason string // empty: accepted
	}{
		"own key":                  {record: good(owner), opts: []storage.Option{storage.WithRecordSigner(owner)}},
		"bucket owner":             {record: good(owner), opts: []storage.Option{ownedBy(owner)}},
		"owner's delegate":         {record: good(stranger), opts: []storage.Option{delegatedTo(stranger)}},
		"sr25519 bucket owner":     {record: good(srOwner), opts: []storage.Option{ownedBy(srOwner)}},
		"wallet-wrapped signature": {record: good(wrappedSigner(owner)), opts: []storage.Option{ownedBy(owner)}},
		"approved by the policy":   {record: good(stranger), opts: []storage.Option{ownedBy(owner), trust(stranger)}},
		"checks turned off": {
			record: &cnsapi.Record{Cid: raw, Name: "agents"}, opts: []storage.Option{storage.WithoutRecordVerification()},
		},

		"another signer": {record: good(stranger), opts: []storage.Option{storage.WithRecordSigner(owner), ownedBy(owner)}, reason: "not trusted"},
		"refused by the policy": {
			record: good(stranger), opts: []storage.Option{trust(owner)}, reason: "not trusted",
		},
		"nobody configured": {record: good(owner), reason: "not trusted"},
		"bucket without a known owner": {
			record: good(owner), opts: []storage.Option{storage.WithBucketOwners(owners{})}, reason: "not trusted",
		},
		"delegate of a bucket without a known owner": {
			record: good(stranger),
			opts:   []storage.Option{storage.WithBucketOwners(owners{result: auth.LookupResult{Delegates: [][]byte{stranger.PublicKey()}}})},
			reason: "not trusted",
		},
		"changed cid": {
			record: edit(good(owner), func(r *cnsapi.Record) { r.Cid = other }), opts: []storage.Option{ownedBy(owner)}, reason: "signature is invalid",
		},
		"changed ttl": {
			record: edit(good(owner), func(r *cnsapi.Record) { r.Ttl = nil }), opts: []storage.Option{ownedBy(owner)}, reason: "signature is invalid",
		},
		"changed signer": {
			record: edit(good(stranger), func(r *cnsapi.Record) { r.Signature.Signer = owner.PublicKey() }), opts: []storage.Option{ownedBy(owner)}, reason: "signature is invalid",
		},
		"record of another name": {
			record: signedRecord(t, owner, "old", raw), opts: []storage.Option{ownedBy(owner)}, reason: `record is for name "old"`,
		},
		"unsigned": {record: &cnsapi.Record{Cid: raw, Name: "agents"}, opts: []storage.Option{ownedBy(owner)}, reason: "signature is empty"},
		"malformed signature": {
			record: edit(good(owner), func(r *cnsapi.Record) { r.Signature.Value = []byte{1} }), opts: []storage.Option{ownedBy(owner)}, reason: "unusable",
		},
		"unknown algorithm": {
			record: edit(good(owner), func(r *cnsapi.Record) { r.Signature.Algorithm = pb.Signature_Algorithm(9) }), opts: []storage.Option{ownedBy(owner)}, reason: "unusable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := (&answers{record: tc.record}).client(t, tc.opts...).ResolveName(context.Background(), testBucket, "agents")
			if tc.reason != "" {
				require.ErrorIs(t, err, storage.ErrRecordRejected)
				require.NotErrorIs(t, err, storage.ErrNameNotFound)
				require.ErrorContains(t, err, tc.reason)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			want, err := storage.CIDString(raw)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

// An owner index or policy that cannot answer is an outage, not a verdict on
// the record, and never lets the record through.
func TestResolveNameReportsAFailedOwnerLookup(t *testing.T) {
	signer := auth.NewEd25519Signer(authtest.NewKey(t).Priv)
	boom := errors.New("index is down")
	a := &answers{record: signedRecord(t, signer, "agents", sumCID(t, []byte("x")))}

	for name, opt := range map[string]storage.Option{
		"index": storage.WithBucketOwners(owners{result: auth.LookupResult{Owner: signer.PublicKey()}, err: boom}),
		"policy": storage.WithTrustedRecordSigners(func(context.Context, storage.RecordRef) (bool, error) {
			return true, boom
		}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := a.client(t, opt).ResolveName(context.Background(), testBucket, "agents")
			require.ErrorIs(t, err, boom)
			require.NotErrorIs(t, err, storage.ErrRecordRejected)
		})
	}
}

func TestContentIsCheckedAgainstItsCID(t *testing.T) {
	ctx := context.Background()
	node := &dagapi.Node{
		Data:  []byte("data"),
		Links: []*dagapi.Link{{Cid: sumCID(t, []byte("l")), Name: "a", Size: 1}, {Cid: sumCID(t, []byte("m")), Name: "b"}},
		Tags:  []*dagapi.Tag{{Key: "k", Value: "v"}},
	}
	encoded, err := proto.Marshal(node)
	require.NoError(t, err)
	nodeCID, err := storage.CIDString(sumCID(t, encoded))
	require.NoError(t, err)
	otherRaw := sumCID(t, []byte("something else"))
	body := bytes.Repeat([]byte{0xab, 1, 2}, storage.PieceChunkSize) // 3 MiB: several messages
	pieceRaw := sumCIDNoT(body)

	t.Run("matching", func(t *testing.T) {
		got, err := (&answers{node: node}).client(t).GetNode(ctx, testBucket, nodeCID)
		require.NoError(t, err)
		assert.True(t, proto.Equal(node, got))
		id, err := (&answers{cid: sumCID(t, encoded)}).client(t).PutNode(ctx, testBucket, node)
		require.NoError(t, err)
		assert.Equal(t, nodeCID, id)
		id, err = (&answers{cid: pieceRaw}).client(t).PutPiece(ctx, testBucket, bytes.NewReader(body), int64(len(body)))
		require.NoError(t, err)
		assert.Equal(t, cid.ToBase32(pieceRaw), id)
	})
	t.Run("GetNode", func(t *testing.T) {
		got, err := (&answers{node: &dagapi.Node{Data: []byte("other")}}).client(t).GetNode(ctx, testBucket, nodeCID)
		require.ErrorIs(t, err, storage.ErrCIDMismatch)
		assert.Nil(t, got)
	})
	t.Run("PutNode", func(t *testing.T) {
		_, err := (&answers{cid: otherRaw}).client(t).PutNode(ctx, testBucket, node)
		require.ErrorIs(t, err, storage.ErrCIDMismatch)
	})
	t.Run("PutPiece", func(t *testing.T) {
		_, err := (&answers{cid: otherRaw}).client(t).PutPiece(ctx, testBucket, bytes.NewReader(body), int64(len(body)))
		require.ErrorIs(t, err, storage.ErrCIDMismatch)
	})
	t.Run("PutPiece with the right hash under another content type", func(t *testing.T) {
		_, err := (&answers{cid: sumCID(t, body)}).client(t).PutPiece(ctx, testBucket, bytes.NewReader(body), int64(len(body)))
		require.ErrorIs(t, err, storage.ErrCIDMismatch)
	})
}

// SeedRecord arranges a name another client can resolve with the checks on.
func TestResolveNameOfASeededRecord(t *testing.T) {
	owner := authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)
	raw := sumCID(t, []byte("x"))
	node.SeedRecord(testBucket, signedRecord(t, auth.NewEd25519Signer(owner.Priv), "agents", raw))
	client := storage.NewClient(node.Conn(), storage.WithToken(writeToken(t, owner, testBucket)),
		storage.WithBucketOwners(owners{result: auth.LookupResult{Owner: owner.Pub}}))

	got, err := client.ResolveName(context.Background(), testBucket, "agents")
	require.NoError(t, err)
	assert.Equal(t, cid.ToBase32(raw), got)
}
