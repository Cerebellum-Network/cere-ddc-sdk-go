package pkg

import (
	"reflect"
	"testing"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/centrifuge/go-substrate-rpc-client/v4/types/codec"
	"github.com/stretchr/testify/assert"
)

type testEvent struct {
	Id    types.U32
	Value types.U64
}

func TestDispatchContractEvent(t *testing.T) {
	known, unhandled, unknown := types.Hash{1}, types.Hash{2}, types.Hash{3}
	want := testEvent{Id: 7, Value: 9}
	encoded, err := codec.Encode(want)
	assert.NoError(t, err)
	valid := append([]byte{0}, encoded...)

	for name, tc := range map[string]struct {
		topic types.Hash
		data  []byte
		want  []testEvent
	}{
		"valid":                {topic: known, data: valid, want: []testEvent{want}},
		"no data":              {topic: known},
		"index only":           {topic: known, data: valid[:1]},
		"truncated arguments":  {topic: known, data: valid[:len(valid)-1]},
		"unknown, no data":     {topic: unknown},
		"unknown, short data":  {topic: unknown, data: []byte{1, 2, 3}},
		"unknown, long data":   {topic: unknown, data: make([]byte, 40)},
		"unhandled event kind": {topic: unhandled, data: valid},
	} {
		t.Run(name, func(t *testing.T) {
			var got []testEvent
			client := &blockchainClient{eventDispatcher: map[types.Hash]ContractEventDispatchEntry{
				known: {
					ArgumentType: reflect.TypeOf(testEvent{}),
					Handler:      func(args interface{}) { got = append(got, *args.(*testEvent)) },
				},
				unhandled: {ArgumentType: reflect.TypeOf(testEvent{})},
			}}
			assert.NotPanics(t, func() {
				client.dispatchContractEvent("0x00", []types.Hash{{9}, tc.topic}, tc.data)
			})
			assert.Equal(t, tc.want, got)
		})
	}
}
