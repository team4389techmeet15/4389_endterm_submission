package app

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestGMXEventBytesBounds(t *testing.T) {
	data := make([]byte, 704)
	put := func(at int, n uint64) { copy(data[at:at+32], gmxUintWord(n)) }
	put(64, 96)
	put(96+5*32, 224)
	put(320, 64)
	put(384, 1)
	put(416, 32)
	put(448, 64)
	put(480, 128)
	put(512, 11)
	copy(data[544:], "reasonBytes")
	put(576, 68)
	payload := make([]byte, 68)
	copy(payload, []byte{0xe0, 0x9a, 0xd0, 0xe9})
	copy(data[608:], payload)
	if got := gmxEventBytes(hexutil.Encode(data), "reasonBytes"); !bytes.Equal(got, payload) {
		t.Fatalf("decoded %x", got)
	}
	for _, at := range []int{64, 256, 320, 384, 416, 448, 480, 512, 576} {
		corrupt := bytes.Clone(data)
		for j := 0; j < 32; j++ {
			corrupt[at+j] = 0xff
		}
		if got := gmxEventBytes(hexutil.Encode(corrupt), "reasonBytes"); got != nil {
			t.Fatalf("accepted corrupt offset at %d", at)
		}
	}
}
