package disclose

import (
	"slices"
	"testing"

	"accesslayer/internal/core"
)

func TestPublicSingleTransfers(t *testing.T) {
	base := []Field{Sender, Recipient, Amount, Fee, Time}
	cases := []struct {
		name string
		p    Payment
		want []Field
	}{
		{
			name: "native_eth_pre_amsterdam",
			p:    Payment{Native: true},
			want: append(slices.Clone(base), Link),
		},
		{
			name: "native_eth_amsterdam",
			p:    Payment{Native: true, Amsterdam: true},
			want: append(slices.Clone(base), ETHTransferLog, Link),
		},
		{
			name: "erc20_pre_amsterdam",
			p:    Payment{},
			want: append(slices.Clone(base), TokenContract, TransferEvent, Link),
		},
		{
			name: "erc20_amsterdam",
			p:    Payment{Amsterdam: true},
			want: append(slices.Clone(base), TokenContract, TransferEvent, Link),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Public(tc.p); !slices.Equal(got, tc.want) {
				t.Errorf("Public(%+v) = %v, want %v", tc.p, got, tc.want)
			}
		})
	}
}

func TestPublicBatchAndDelegatedRedemption(t *testing.T) {
	// Mixed ETH + ERC-20 EIP-7702 atomic batch on Amsterdam with upgraded delegator.
	mixedBatch := PublicBatch([]Payment{{Native: true}, {Native: false}}, true, true)
	wantMixed := []Field{
		Sender, Recipient, Amount, Fee, Time,
		TokenContract, TransferEvent, ETHTransferLog,
		DelegatorUpgraded, Link,
	}
	if !slices.Equal(mixedBatch, wantMixed) {
		t.Fatalf("PublicBatch(mixed) = %v, want %v", mixedBatch, wantMixed)
	}

	// ETH-only atomic batch pre-Amsterdam without new upgrade flag.
	ethBatch := PublicBatch([]Payment{{Native: true}, {Native: true}}, false, false)
	wantETHBatch := []Field{Sender, Recipient, Amount, Fee, Time, Link}
	if !slices.Equal(ethBatch, wantETHBatch) {
		t.Fatalf("PublicBatch(eth only) = %v, want %v", ethBatch, wantETHBatch)
	}

	// Delegated ERC-20 redemption reveals token_contract, transfer_event, session_delegate, and delegator_upgraded when relevant.
	redToken := PublicRedemption([]Payment{{Native: false}}, true, true)
	wantRedToken := []Field{
		Sender, Recipient, Amount, Fee, Time,
		TokenContract, TransferEvent,
		DelegatorUpgraded, SessionDelegate, Link,
	}
	if !slices.Equal(redToken, wantRedToken) {
		t.Fatalf("PublicRedemption(erc20) = %v, want %v", redToken, wantRedToken)
	}

	// Delegated native ETH redemption on Amsterdam when owner already upgraded.
	redETH := PublicRedemption([]Payment{{Native: true}}, true, false)
	wantRedETH := []Field{
		Sender, Recipient, Amount, Fee, Time,
		ETHTransferLog, SessionDelegate, Link,
	}
	if !slices.Equal(redETH, wantRedETH) {
		t.Fatalf("PublicRedemption(eth) = %v, want %v", redETH, wantRedETH)
	}
}

func TestObservers(t *testing.T) {
	if got := Observers(core.Anvil); !slices.Equal(got, []Observer{ProfileRPC, WalletRPC, MetaMaskSecurityAlerts}) {
		t.Errorf("Anvil observers = %v", got)
	}
	if got := Observers(core.Sepolia); !slices.Equal(got, []Observer{ProfileRPC, WalletRPC, MetaMaskBalanceChanges, MetaMaskSecurityAlerts}) {
		t.Errorf("Sepolia observers = %v", got)
	}
	if got := RedemptionObservers(); !slices.Equal(got, []Observer{ProfileRPC, BroadcastRPC}) {
		t.Errorf("RedemptionObservers = %v", got)
	}
}
