package blockchain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	gsrpc "github.com/centrifuge/go-substrate-rpc-client/v4"
	"github.com/centrifuge/go-substrate-rpc-client/v4/client"
	"github.com/centrifuge/go-substrate-rpc-client/v4/registry"
	"github.com/centrifuge/go-substrate-rpc-client/v4/registry/exec"
	"github.com/centrifuge/go-substrate-rpc-client/v4/registry/parser"
	"github.com/centrifuge/go-substrate-rpc-client/v4/registry/retriever"
	"github.com/centrifuge/go-substrate-rpc-client/v4/registry/state"
	"github.com/centrifuge/go-substrate-rpc-client/v4/rpc"
	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"golang.org/x/sync/errgroup"

	"github.com/cerebellum-network/cere-ddc-sdk-go/blockchain/pallets"
)

const (
	// EventsListeningTimeout stop events listening when no new events received for this time.
	EventsListeningTimeout = 60 * time.Second
)

var (
	ErrHeaderChannelClosed = errors.New("header channel closed")
)

type EventsListener func(events []*parser.Event, blockNumber types.BlockNumber, blockHash types.Hash) error

type Client struct {
	*gsrpc.SubstrateAPI

	mu              sync.Mutex
	eventsListeners map[*EventsListener]struct{}

	DdcClusters  pallets.DdcClustersApi
	DdcCustomers pallets.DdcCustomersApi
	DdcNodes     pallets.DdcNodesApi
	DdcPayouts   pallets.DdcPayoutsApi
}

// ClientOption configures a Client.
type ClientOption func(*clientOptions)

type clientOptions struct {
	requestTimeout time.Duration
}

// WithRequestTimeout bounds every RPC call the client makes, including the per-block reads
// ListenEvents makes. A call that runs past it fails with context.DeadlineExceeded instead of
// waiting forever on a connection that stopped answering. Zero or a negative value sets no bound.
func WithRequestTimeout(timeout time.Duration) ClientOption {
	return func(o *clientOptions) {
		o.requestTimeout = timeout
	}
}

func NewClient(url string, opts ...ClientOption) (*Client, error) {
	var options clientOptions
	for _, opt := range opts {
		opt(&options)
	}

	cl, err := client.Connect(url)
	if err != nil {
		return nil, err
	}
	substrateApi, err := substrateAPIOver(cl, options.requestTimeout)
	if err != nil {
		return nil, err
	}
	meta, err := substrateApi.RPC.State.GetMetadataLatest()
	if err != nil {
		substrateApi.Client.Close()
		return nil, err
	}

	return &Client{
		SubstrateAPI:    substrateApi,
		eventsListeners: make(map[*EventsListener]struct{}),
		DdcClusters:     pallets.NewDdcClustersApi(substrateApi, meta),
		DdcCustomers:    pallets.NewDdcCustomersApi(substrateApi, meta),
		DdcNodes:        pallets.NewDdcNodesApi(substrateApi, meta),
		DdcPayouts:      pallets.NewDdcPayoutsApi(substrateApi, meta),
	}, nil
}

// Close closes the client's connection to the chain.
func (c *Client) Close() {
	c.SubstrateAPI.Client.Close()
}

// substrateAPIOver builds the API over cl, bounding each call by requestTimeout when it is
// positive. It closes cl when the API cannot be built.
func substrateAPIOver(cl client.Client, requestTimeout time.Duration) (*gsrpc.SubstrateAPI, error) {
	cl = withRequestTimeout(cl, requestTimeout)
	newRPC, err := rpc.NewRPC(cl)
	if err != nil {
		cl.Close()
		return nil, err
	}

	return &gsrpc.SubstrateAPI{RPC: newRPC, Client: cl}, nil
}

func withRequestTimeout(cl client.Client, timeout time.Duration) client.Client {
	if timeout <= 0 {
		return cl
	}

	return deadlineClient{Client: cl, timeout: timeout}
}

// deadlineClient bounds every call on the connection it wraps. gsrpc calls with
// context.Background(), so a response that never arrives would otherwise block forever.
type deadlineClient struct {
	client.Client
	timeout time.Duration
}

func (d deadlineClient) Call(result interface{}, method string, args ...interface{}) error {
	return d.CallContext(context.Background(), result, method, args...)
}

func (d deadlineClient) CallContext(ctx context.Context, result interface{}, method string, args ...interface{}) error {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	return d.Client.CallContext(ctx, result, method, args...)
}

// ListenEvents listens for blockchain events and sequentially calls registered events listeners to
// process incoming events. It starts from the block begin and calls callback after when all events
// listeners already called on a block events.
//
// ListenEvents always returns a non-nil error from a registered events listener or a callback
// after.
func (c *Client) ListenEvents(
	ctx context.Context,
	begin types.BlockNumber,
	after func(blockNumber types.BlockNumber, blockHash types.Hash) error,
) error {
	sub, err := c.RPC.Chain.SubscribeNewHeads()
	if err != nil {
		return err
	}

	retriever, err := retriever.NewEventRetriever(
		parser.NewEventParser(),
		state.NewEventProvider(c.RPC.State),
		c.RPC.State,
		registry.NewFactory(),
		exec.NewRetryableExecutor[*types.StorageDataRaw](exec.WithMaxRetryCount(0)),
		exec.NewRetryableExecutor[[]*parser.Event](exec.WithMaxRetryCount(0)),
	)
	if err != nil {
		return err
	}

	g, ctx := errgroup.WithContext(ctx)

	liveHeadersC := sub.Chan()
	g.Go(func() error {
		defer sub.Unsubscribe()

		<-ctx.Done()

		return ctx.Err()
	})

	// Query historical headers.
	histHeadersC := make(chan types.Header)

	g.Go(func() error {
		defer close(histHeadersC)

		firstLiveHeader, err := getFirstLiveHeader(ctx, liveHeadersC)
		if err != nil {
			return err
		}

		for block := begin; block < firstLiveHeader.Number; block++ {
			blockHash, err := c.RPC.Chain.GetBlockHash(uint64(block))
			if err != nil {
				return err
			}

			header, err := c.RPC.Chain.GetHeader(blockHash)
			if err != nil {
				return err
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case histHeadersC <- *header:
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case histHeadersC <- firstLiveHeader:
		}

		return nil
	})

	// Sequence historical and live headers.
	headersC := make(chan types.Header, 2)

	g.Go(func() error {
		defer close(headersC)

		if err = forwardHeaders(ctx, histHeadersC, headersC); err != nil {
			return err
		}

		return forwardHeaders(ctx, liveHeadersC, headersC)
	})

	// Retrieve events skipping blocks before 'begin'.
	eventsC := make(chan blockEvents, 2)
	defer close(eventsC)

	g.Go(func() error {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case header, ok := <-headersC:
				if !ok {
					return ErrHeaderChannelClosed
				}

				if header.Number < begin {
					continue
				}

				hash, err := c.RPC.Chain.GetBlockHash(uint64(header.Number))
				if err != nil {
					return err
				}

				events, err := retriever.GetEvents(hash)
				if err != nil {
					return err
				}

				select {
				case <-ctx.Done():
					return ctx.Err()
				case eventsC <- blockEvents{
					Events: events,
					Hash:   hash,
					Number: header.Number,
				}:
				}
			}
		}
	})

	// Invoke listeners.
	g.Go(func() error {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case blockEvents := <-eventsC:
				for callback := range c.eventsListeners {
					err := (*callback)(blockEvents.Events, blockEvents.Number, blockEvents.Hash)
					if err != nil {
						return fmt.Errorf("callback func failed: %w", err)
					}
				}

				if after != nil {
					err := after(blockEvents.Number, blockEvents.Hash)
					if err != nil {
						return fmt.Errorf("after func failed: %w", err)
					}
				}

			// Watchdog for the websocket. It silently hangs sometimes with no error nor new events. In
			// all Cere blockchain runtimes we have `pallet-timestamp` which makes at least one event
			// (System.ExtrinsicSuccess for the timestamp.set extrinsic) per block.
			case <-time.After(EventsListeningTimeout):
				return context.DeadlineExceeded
			}
		}
	})

	return g.Wait()
}

func forwardHeaders(ctx context.Context, from <-chan types.Header, to chan types.Header) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case header, ok := <-from:
			if !ok {
				return nil
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case to <- header:
			}
		}
	}
}

func getFirstLiveHeader(ctx context.Context, c <-chan types.Header) (types.Header, error) {
	select {
	case <-ctx.Done():
		return types.Header{}, ctx.Err()
	case firstLiveHeader, ok := <-c:
		if !ok {
			return types.Header{}, ErrHeaderChannelClosed
		}

		return firstLiveHeader, nil
	}
}

// RegisterEventsListener subscribes given callback to blockchain events.
func (c *Client) RegisterEventsListener(callback EventsListener) context.CancelFunc {
	c.mu.Lock()
	c.eventsListeners[&callback] = struct{}{}
	c.mu.Unlock()

	once := sync.Once{}
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.eventsListeners, &callback)
			c.mu.Unlock()
		})
	}
}

type blockEvents struct {
	Events []*parser.Event
	Hash   types.Hash
	Number types.BlockNumber
}
