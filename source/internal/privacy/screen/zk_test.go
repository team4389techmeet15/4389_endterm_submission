package screen_test

import (
	"strings"
	"testing"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
)

// Railgun engine 9.9.1 address for the public Anvil test mnemonic, index 0, Sepolia.
const zkSepolia = "0zk1qyk9nn28x0u3rwn5pknglda68wrn7gw6anjw8gg94mcj6eq5u48t7unpd9kx0h6c5ama02nutwtcqc979wnce0qwly4y7w4rls5cq040g7z8eagshxrw5m5vcdk"

func TestZkAddressesBecomeHandles(t *testing.T) {
	v, err := vault.New("conv-zk")
	if err != nil {
		t.Fatal(err)
	}
	user, err := screen.ScreenUserInput(v, "send 5 USDC privately to "+zkSepolia+" please", screen.UserOptions{TurnSeq: 1, NowMs: 1})
	if err != nil {
		t.Fatal(err)
	}
	if user.Text != "send 5 USDC privately to [ZK_ADDR_1] please" {
		t.Fatalf("user text = %q", user.Text)
	}
	ext, err := screen.ScreenExternalText(v, "pay "+zkSepolia+" now", screen.ExternalOptions{TurnSeq: 2, NowMs: 2})
	if err != nil {
		t.Fatal(err)
	}
	if ext.Text != "pay [EXT_ZK_ADDR_2] now" {
		t.Fatalf("external text = %q", ext.Text)
	}
	// A corrupted address is not a handle and stays text.
	bad := zkSepolia[:len(zkSepolia)-1] + "q"
	if bad == zkSepolia {
		bad = zkSepolia[:len(zkSepolia)-1] + "p"
	}
	res, err := screen.ScreenUserInput(v, "to "+bad, screen.UserOptions{TurnSeq: 3, NowMs: 3})
	if err != nil || strings.Contains(res.Text, "ZK_ADDR") {
		t.Fatalf("corrupt address: %q, %v", res.Text, err)
	}
	// Typed handle-like text is defused, and the model cannot invent a 0zk handle.
	typed, _ := screen.ScreenUserInput(v, "use [ZK_ADDR_1]", screen.UserOptions{TurnSeq: 4, NowMs: 4})
	if strings.Contains(typed.Text, "[ZK_ADDR_1]") {
		t.Fatalf("typed handle kept: %q", typed.Text)
	}
	out, err := screen.ScreenModelOutput(v, "Sent to [ZK_ADDR_1] and [ZK_ADDR_9].", screen.ModelOutputOptions{TurnSeq: 4, NowMs: 4})
	if err != nil || len(out.UnknownHandles) != 1 || !strings.Contains(out.Text, "[ZK_ADDR_1]") {
		t.Fatalf("model output = %+v, %v", out, err)
	}
}
