package blockchain

import (
	"context"
	"errors"
	"testing"
	"time"

	gsrpc "github.com/centrifuge/go-substrate-rpc-client/v4"
	"github.com/centrifuge/go-substrate-rpc-client/v4/client"
	gethrpc "github.com/centrifuge/go-substrate-rpc-client/v4/gethrpc"
	"github.com/centrifuge/go-substrate-rpc-client/v4/rpc/chain"
)

// silentConn never answers: a call returns only when its context ends.
type silentConn struct{ closed *int }

func (s silentConn) Call(result interface{}, method string, args ...interface{}) error {
	return s.CallContext(context.Background(), result, method, args...)
}

func (silentConn) CallContext(ctx context.Context, _ interface{}, _ string, _ ...interface{}) error {
	<-ctx.Done()
	return ctx.Err()
}

func (silentConn) Subscribe(
	context.Context, string, string, string, string, interface{}, ...interface{},
) (*gethrpc.ClientSubscription, error) {
	return nil, nil
}

func (silentConn) URL() string { return "" }

func (s silentConn) Close() { *s.closed++ }

func withinSeconds(t *testing.T, call func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the call is still blocked on a connection that never answers")
		return nil
	}
}

func TestABlockHashReadOnASilentConnectionFailsWithTheRequestTimeout(t *testing.T) {
	closed := 0
	conn := withRequestTimeout(silentConn{closed: &closed}, 20*time.Millisecond)

	err := withinSeconds(t, func() error {
		_, err := chain.NewChain(conn).GetBlockHash(1)
		return err
	})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context.DeadlineExceeded", err)
	}
}

func TestAClientWithARequestTimeoutFailsAndClosesASilentConnectionInsteadOfBlocking(t *testing.T) {
	closed := 0

	err := withinSeconds(t, func() error {
		_, err := substrateAPIOver(silentConn{closed: &closed}, 20*time.Millisecond)
		return err
	})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context.DeadlineExceeded", err)
	}
	if closed != 1 {
		t.Fatalf("the connection was closed %d times, want 1", closed)
	}
}

func TestWithoutARequestTimeoutTheConnectionIsUsedAsIs(t *testing.T) {
	closed := 0
	conn := client.Client(silentConn{closed: &closed})

	if withRequestTimeout(conn, 0) != conn {
		t.Fatal("a zero timeout wrapped the connection")
	}
}

func TestCloseClosesTheClientsConnection(t *testing.T) {
	closed := 0
	c := &Client{SubstrateAPI: &gsrpc.SubstrateAPI{Client: silentConn{closed: &closed}}}

	c.Close()

	if closed != 1 {
		t.Fatalf("the connection was closed %d times, want 1", closed)
	}
}
