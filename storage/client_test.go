package storage_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cerebellum-network/cere-ddc-sdk-go/auth"
	"github.com/cerebellum-network/cere-ddc-sdk-go/auth/authtest"
	"github.com/cerebellum-network/cere-ddc-sdk-go/auth/pb"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/cnsapi"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/dagapi"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/storagetest"
)

const testBucket uint64 = 4242

// writeToken is what a storage node demands for a write: signed by the bucket
// owner, naming the bucket, granting PUT and GET.
func writeToken(t *testing.T, owner authtest.Keypair, bucket uint64) string {
	t.Helper()
	return authtest.Encode58(t, authtest.BuildChain(t, authtest.Level{
		Signer:    owner,
		Ops:       []pb.Operation{pb.Operation_PUT, pb.Operation_GET},
		BucketID:  bucket,
		ExpiresIn: time.Hour,
	}))
}

func newClient(t *testing.T, conn grpc.ClientConnInterface, token string) *storage.Client {
	t.Helper()
	return storage.NewClient(conn,
		storage.WithToken(token),
		storage.WithRecordSigner(auth.NewEd25519Signer(authtest.NewKey(t).Priv)))
}

// The whole surface end to end over the storage node's gRPC contracts: a raw
// piece, a DAG node linking it, a CNS name over the node, then resolving the
// name and reading the node back.
func TestClientWritesANodeAndANameAndReadsThemBackByName(t *testing.T) {
	ctx := context.Background()
	owner := authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)
	client := newClient(t, node.Conn(), writeToken(t, owner, testBucket))

	body := []byte("export default {}\n")
	pieceCID, err := client.PutPiece(ctx, testBucket, bytes.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	assert.Equal(t, body, node.Piece(testBucket, pieceCID))

	pieceBytes, err := storage.CIDBytes(pieceCID)
	require.NoError(t, err)
	want := &dagapi.Node{
		Links: []*dagapi.Link{{Cid: pieceBytes, Name: "bundle.js", Size: uint64(len(body))}},
		Tags:  []*dagapi.Tag{{Key: "k", Value: "v"}},
	}
	nodeCID, err := client.PutNode(ctx, testBucket, want)
	require.NoError(t, err)
	require.NoError(t, client.PutName(ctx, testBucket, "agents", nodeCID))

	resolved, err := client.ResolveName(ctx, testBucket, "agents")
	require.NoError(t, err)
	assert.Equal(t, nodeCID, resolved)
	got, err := client.GetNode(ctx, testBucket, resolved)
	require.NoError(t, err)
	assert.True(t, proto.Equal(want, got), "node read back by name differs")
	assert.Equal(t, "bundle.js", got.SearchLinkByName("bundle.js").GetName())
}

// An unknown name is the only resolve failure that means "no such name";
// a missing bucket is NotFound too, and must stay a plain error.
func TestResolveNameDistinguishesAMissingNameFromAMissingBucket(t *testing.T) {
	ctx := context.Background()
	owner := authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)
	client := newClient(t, node.Conn(), writeToken(t, owner, testBucket))

	_, err := client.ResolveName(ctx, testBucket, "agents")
	require.ErrorIs(t, err, storage.ErrNameNotFound)

	_, err = client.ResolveName(ctx, testBucket+1, "agents")
	require.Error(t, err)
	require.NotErrorIs(t, err, storage.ErrNameNotFound)
}

// A storage node answers a name nobody wrote with codes.Unknown "no result":
// no replica it asked holds the name's metadata. That, and NotFound "unknown
// cns record", mean the name is absent; a missing bucket, an unreachable node
// or another Unknown error do not.
func TestResolveNameReadsTheNodesAbsentAnswersAsNameNotFound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		missing bool
	}{
		{"no result", status.Error(codes.Unknown, "no result"), true},
		{"unknown cns record", status.Error(codes.NotFound, "unknown cns record"), true},
		{"missing bucket", status.Error(codes.NotFound, "bucket not found"), false},
		{"other unknown error", status.Error(codes.Unknown, "inputs is empty"), false},
		{"unavailable no result", status.Error(codes.Unavailable, "no result"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := storage.NewClient(failingCNS{err: tc.err}.serve(t), storage.WithToken("token"))
			_, err := client.ResolveName(context.Background(), testBucket, "agents")
			require.Error(t, err)
			if tc.missing {
				require.ErrorIs(t, err, storage.ErrNameNotFound)
			} else {
				require.NotErrorIs(t, err, storage.ErrNameNotFound)
			}
		})
	}
}

// A token signed by somebody who does not own the bucket writes nothing.
func TestAWriteWithAForeignTokenIsRefused(t *testing.T) {
	ctx := context.Background()
	owner, stranger := authtest.NewKey(t), authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)
	client := newClient(t, node.Conn(), writeToken(t, stranger, testBucket))

	_, err := client.PutNode(ctx, testBucket, &dagapi.Node{})
	require.Error(t, err)
	assert.Zero(t, node.Writes(testBucket))
}

// A storage node verifies a CNS record's signature over the record marshaled
// without its signature, signed as-is. Pinned with a fixed key and record
// against a hand-computed ed25519 signature.
func TestPutNameSignsTheRawRecordBytes(t *testing.T) {
	seed, _ := hex.DecodeString("0101010101010101010101010101010101010101010101010101010101010101")
	key := ed25519.NewKeyFromSeed(seed)
	capture := &capturingCNS{}
	client := storage.NewClient(capture.serve(t),
		storage.WithToken("token"), storage.WithRecordSigner(auth.NewEd25519Signer(key)))

	raw := sumCID(t, []byte("record"))
	cidString, err := storage.CIDString(raw)
	require.NoError(t, err)
	require.NoError(t, client.PutName(context.Background(), testBucket, "agents", cidString))

	rec := capture.put.GetRecord()
	require.NotNil(t, rec)
	unsigned, err := proto.Marshal(&cnsapi.Record{Cid: raw, Name: "agents"})
	require.NoError(t, err)
	sig := rec.GetSignature()
	assert.Equal(t, pb.Signature_ED_25519, sig.GetAlgorithm())
	assert.Equal(t, []byte(key.Public().(ed25519.PublicKey)), sig.GetSigner())
	assert.Equal(t, ed25519.Sign(key, unsigned), sig.GetValue(), "signature over proto.Marshal of the unsigned record")
	assert.Equal(t, testBucket, capture.put.GetBucketId())
	assert.Equal(t, []string{"token"}, capture.tokens)
}

// sr25519 record signers work too, as on a storage node.
func TestPutNameWithAnSr25519Signer(t *testing.T) {
	ctx := context.Background()
	owner := authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)
	signer, err := auth.NewSr25519Signer([32]byte{7})
	require.NoError(t, err)
	client := storage.NewClient(node.Conn(), storage.WithToken(writeToken(t, owner, testBucket)), storage.WithRecordSigner(signer))

	nodeCID, err := client.PutNode(ctx, testBucket, &dagapi.Node{Data: []byte("x")})
	require.NoError(t, err)
	require.NoError(t, client.PutName(ctx, testBucket, "agents", nodeCID))
	assert.Equal(t, pb.Signature_SR_25519, node.Name(testBucket, "agents").GetSignature().GetAlgorithm())
}

func TestPutPieceStreamsMetadataThenOneMiBChunks(t *testing.T) {
	capture := &capturingFile{}
	client := storage.NewClient(capture.serve(t), storage.WithToken("token"))
	body := bytes.Repeat([]byte{0xab}, storage.PieceChunkSize*2+512)

	_, err := client.PutPiece(context.Background(), testBucket, bytes.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	require.Len(t, capture.messages, 4)
	meta := capture.messages[0].GetMetadata()
	require.NotNil(t, meta)
	assert.Equal(t, testBucket, meta.GetBucketId())
	assert.Equal(t, uint64(len(body)), meta.GetSize())
	assert.Len(t, capture.messages[1].GetContent().GetData(), storage.PieceChunkSize)
	assert.Len(t, capture.messages[2].GetContent().GetData(), storage.PieceChunkSize)
	assert.Len(t, capture.messages[3].GetContent().GetData(), 512)
	assert.Equal(t, []string{"token"}, capture.tokens)
}

func TestPutPieceChecksTheSize(t *testing.T) {
	capture := &capturingFile{}
	client := storage.NewClient(capture.serve(t), storage.WithToken("token"))
	ctx := context.Background()

	_, err := client.PutPiece(ctx, testBucket, bytes.NewReader([]byte("abc")), 4)
	require.ErrorContains(t, err, "content is 3 bytes, announced 4")
	_, err = client.PutPiece(ctx, testBucket, bytes.NewReader([]byte("abcde")), 4)
	require.ErrorContains(t, err, "longer than the announced 4 bytes")
	_, err = client.PutPiece(ctx, testBucket, bytes.NewReader(nil), 0)
	require.ErrorContains(t, err, "size must be positive")
	_, err = client.PutPiece(ctx, testBucket, bytes.NewReader(nil), storage.MaxRawPieceSize+1)
	require.ErrorContains(t, err, "raw piece limit")
}

// A reader that fails mid-body surfaces the reader's error, not the node's
// answer to the truncated stream.
func TestPutPieceSurfacesTheReadersError(t *testing.T) {
	capture := &capturingFile{}
	client := storage.NewClient(capture.serve(t), storage.WithToken("token"))
	boom := errors.New("disk on fire")

	_, err := client.PutPiece(context.Background(), testBucket, io.MultiReader(bytes.NewReader([]byte("ab")), errReader{boom}), 10)
	require.ErrorIs(t, err, boom)
}

func TestCallsWithoutATokenOrSignerFailFast(t *testing.T) {
	ctx := context.Background()
	owner := authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)

	_, err := storage.NewClient(node.Conn()).PutNode(ctx, testBucket, &dagapi.Node{})
	require.ErrorIs(t, err, storage.ErrNoToken)

	nodeCID, err := storage.NewClient(node.Conn(), storage.WithToken(writeToken(t, owner, testBucket))).
		PutNode(ctx, testBucket, &dagapi.Node{Data: []byte("x")})
	require.NoError(t, err)
	err = storage.NewClient(node.Conn(), storage.WithToken(writeToken(t, owner, testBucket))).
		PutName(ctx, testBucket, "agents", nodeCID)
	require.ErrorIs(t, err, storage.ErrNoRecordSigner)
}

func TestWithTokenSourceIsAskedPerCall(t *testing.T) {
	capture := &capturingFile{}
	calls := 0
	client := storage.NewClient(capture.serve(t), storage.WithTokenSource(func(context.Context) (string, error) {
		calls++
		return "token" + string(rune('0'+calls)), nil
	}))
	for range 2 {
		_, err := client.PutPiece(context.Background(), testBucket, bytes.NewReader([]byte("a")), 1)
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"token1", "token2"}, capture.tokens)
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// An upload PutPiece abandons is cancelled, not half-closed: the node has seen
// every announced byte here, and a clean end of stream would let it commit the
// piece while the caller is told the upload failed.
func TestAnAbandonedPutPieceStoresNothing(t *testing.T) {
	owner := authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)
	client := newClient(t, node.Conn(), writeToken(t, owner, testBucket))

	body := bytes.Repeat([]byte{0xcd}, storage.PieceChunkSize+1)
	_, err := client.PutPiece(context.Background(), testBucket, bytes.NewReader(body), storage.PieceChunkSize)
	require.ErrorContains(t, err, "longer than the announced")
	assert.Never(t, func() bool { return node.Writes(testBucket) > 0 }, 300*time.Millisecond, 10*time.Millisecond)
}

// The call's token wins over the client's.
func TestCallTokenOverridesTheClientToken(t *testing.T) {
	capture := &capturingFile{}
	client := storage.NewClient(capture.serve(t), storage.WithToken("ownTok"))
	ctx := context.Background()

	_, err := client.PutPiece(ctx, testBucket, bytes.NewReader([]byte("a")), 1)
	require.NoError(t, err)
	_, err = client.PutPiece(ctx, testBucket, bytes.NewReader([]byte("a")), 1, storage.CallToken("bucketTok"))
	require.NoError(t, err)
	_, err = storage.NewClient(capture.serve(t)).PutPiece(ctx, testBucket, bytes.NewReader([]byte("a")), 1, storage.CallToken("mineTok"))
	require.NoError(t, err)
	assert.Equal(t, []string{"ownTok", "bucketTok", "mineTok"}, capture.tokens)
}

// A node that refuses an upload after the metadata message ends the stream;
// the client must report the node's status, not the EOF its next Send gets.
func TestARefusedLargeUploadReportsTheNodesStatus(t *testing.T) {
	owner, stranger := authtest.NewKey(t), authtest.NewKey(t)
	node := storagetest.Start(t, owner.Pub, testBucket)
	client := newClient(t, node.Conn(), writeToken(t, stranger, testBucket))

	body := bytes.Repeat([]byte{0x5a}, 4*storage.PieceChunkSize)
	_, err := client.PutPiece(context.Background(), testBucket, bytes.NewReader(body), int64(len(body)))
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "got %v", err)
	assert.Zero(t, node.Writes(testBucket))
}

func TestATokenThatIsNotBase58IsRefusedBeforeTheCall(t *testing.T) {
	capture := &capturingFile{}
	_, err := storage.NewClient(capture.serve(t), storage.WithToken("CgH/")).
		PutPiece(context.Background(), testBucket, bytes.NewReader([]byte("a")), 1)
	require.ErrorIs(t, err, storage.ErrInvalidToken)
	assert.Empty(t, capture.tokens)
}
