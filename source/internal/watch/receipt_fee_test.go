package watch

import "testing"

func TestReceiptFee(t *testing.T) {
	cases := []struct{ gas, price, want string }{
		{"0x5208", "0x3b9aca00", "21000000000000"}, // 21000 gas at 1 gwei
		{"", "0x1", ""},
		{"0x5208", "", ""},
		{"5208", "0x1", ""},
		{"0xzz", "0x1", ""},
	}
	for _, c := range cases {
		if got := receiptFee(c.gas, c.price); got != c.want {
			t.Errorf("receiptFee(%q, %q) = %q, want %q", c.gas, c.price, got, c.want)
		}
	}
}
