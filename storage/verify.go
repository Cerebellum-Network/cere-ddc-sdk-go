package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash"

	mh "github.com/multiformats/go-multihash"
	"google.golang.org/protobuf/proto"

	"github.com/cerebellum-network/cere-ddc-sdk-go/auth"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/cid"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/cnsapi"
	"github.com/cerebellum-network/cere-ddc-sdk-go/storage/dagapi"
)

var (
	// ErrRecordRejected is returned by ResolveName for a CNS record that is for
	// another name, is not validly signed, or is signed by a key that is not
	// trusted for the bucket.
	ErrRecordRejected = errors.New("cns record rejected")

	// ErrCIDMismatch is returned when content and the CID a storage node gives
	// for it, or was asked for, do not belong together.
	ErrCIDMismatch = errors.New("content does not match its cid")
)

// RecordRef names a CNS record and the public key that signed it.
type RecordRef struct {
	BucketID uint64
	Name     string
	Signer   []byte
}

type recordVerifier struct {
	off    bool
	owners auth.BucketOwnerIndex
	policy func(context.Context, RecordRef) (bool, error)
}

// WithBucketOwners makes ResolveName accept records signed by the bucket's
// on-chain owner, which it asks owners for on every call. The indexer module's
// Client is one such index, and caches its answers.
func WithBucketOwners(owners auth.BucketOwnerIndex) Option {
	return func(c *Client) { c.verify.owners = owners }
}

// WithTrustedRecordSigners makes ResolveName accept records from the signers
// policy approves, such as accounts the bucket owner lets write names. It is
// asked only about validly signed records that neither the client's own key nor
// the bucket owner signed. An error from policy fails the call.
func WithTrustedRecordSigners(policy func(context.Context, RecordRef) (bool, error)) Option {
	return func(c *Client) { c.verify.policy = policy }
}

// WithoutRecordVerification makes ResolveName return whatever record the
// storage node answers with, unchecked. The node is then trusted to map names
// to the right CIDs.
func WithoutRecordVerification() Option {
	return func(c *Client) { c.verify.off = true }
}

func (c *Client) verifyRecord(ctx context.Context, bucketID uint64, name string, record *cnsapi.Record) error {
	if c.verify.off {
		return nil
	}
	if record.GetName() != name {
		return fmt.Errorf("%w: record is for name %q", ErrRecordRejected, record.GetName())
	}
	valid, err := auth.VerifySignature(record)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRecordRejected, err)
	}
	if !valid {
		return fmt.Errorf("%w: signature is invalid", ErrRecordRejected)
	}
	signer := record.GetSignature().GetSigner()
	trusted, err := c.trustsSigner(ctx, RecordRef{BucketID: bucketID, Name: name, Signer: signer})
	if err != nil {
		return fmt.Errorf("check record signer: %w", err)
	}
	if !trusted {
		return fmt.Errorf("%w: signer %x is not trusted for bucket %d", ErrRecordRejected, signer, bucketID)
	}
	return nil
}

func (c *Client) trustsSigner(ctx context.Context, ref RecordRef) (bool, error) {
	if c.signer != nil && bytes.Equal(c.signer.PublicKey(), ref.Signer) {
		return true, nil
	}
	if c.verify.owners != nil {
		bucket, err := c.verify.owners.Lookup(ctx, ref.BucketID)
		if err != nil {
			return false, fmt.Errorf("bucket owner: %w", err)
		}
		if bytes.Equal(bucket.Owner, ref.Signer) {
			return true, nil
		}
	}
	if c.verify.policy != nil {
		return c.verify.policy(ctx, ref)
	}
	return false, nil
}

// newContentHasher returns the hash DDC CIDs are made of. A storage node builds
// a raw piece's CID from a tree over its blocks, whose root is this same hash of
// the whole piece.
func newContentHasher() (hash.Hash, error) {
	return mh.GetHasher(uint64(cid.MhTypeBlake3))
}

// checkNode checks that id is the CID of node. A storage node hashes the
// protobuf encoding of the node, which has one form: its fields hold no maps.
func checkNode(id []byte, node *dagapi.Node) error {
	encoded, err := proto.Marshal(node)
	if err != nil {
		return err
	}
	hasher, err := newContentHasher()
	if err != nil {
		return err
	}
	_, _ = hasher.Write(encoded) // a hash.Hash never returns an error
	return checkCID(id, cid.ContentTypeDagPb, hasher.Sum(nil))
}

func checkCID(raw []byte, contentType cid.ContentType, digest []byte) error {
	id, err := cid.DecodeAndValidate(raw, contentType)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCIDMismatch, err)
	}
	if !bytes.Equal(id.RawHash, digest) {
		return ErrCIDMismatch
	}
	return nil
}
