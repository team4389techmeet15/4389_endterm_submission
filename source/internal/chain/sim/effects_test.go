package sim

import (
	"errors"
	"math/big"
	"slices"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func mustAddr(t *testing.T, raw string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(raw)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", raw, err)
	}
	return a
}

func mustUnits(t *testing.T, dec string) core.Units {
	t.Helper()
	u, err := core.ParseUnits(dec)
	if err != nil {
		t.Fatalf("ParseUnits(%q): %v", dec, err)
	}
	return u
}

func makeTransferLog(emitter, from, to core.Address, amount *big.Int) types.Log {
	data := make([]byte, 32)
	amount.FillBytes(data)
	return types.Log{
		Address: common.Address(emitter),
		Topics: []common.Hash{
			common.Hash(registry.TopicTransfer),
			common.BytesToHash(from[:]),
			common.BytesToHash(to[:]),
		},
		Data: data,
	}
}

func makeApprovalLog(token, owner, spender core.Address, amount *big.Int) types.Log {
	data := make([]byte, 32)
	amount.FillBytes(data)
	return types.Log{
		Address: common.Address(token),
		Topics: []common.Hash{
			common.Hash(registry.TopicApproval),
			common.BytesToHash(owner[:]),
			common.BytesToHash(spender[:]),
		},
		Data: data,
	}
}

// testAddresses returns synthetic accounts and two listed ERC-20 tokens of chain 31337.
// tst is DAI, the second token that the hidden-drain checks watch.
func testAddresses(t *testing.T) (sender, recipient, recipient2, owner, session, usdc, tst core.Address) {
	t.Helper()
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	uTok, _ := reg.BySymbol("USDC")
	tTok, ok := reg.BySymbol("DAI")
	if !ok {
		t.Fatal("DAI missing from the anvil registry")
	}
	sender = mustAddr(t, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
	recipient = mustAddr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	recipient2 = mustAddr(t, "0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	owner = mustAddr(t, "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65")
	session = mustAddr(t, "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	return sender, recipient, recipient2, owner, session, uTok.Address, tTok.Address
}

func cleanETHFixture(t *testing.T, amsterdam bool) (chain.Payment, Effects, FeeQuote) {
	t.Helper()
	sender, recipient, _, _, _, usdc, tst := testAddresses(t)
	pay := chain.Payment{
		ChainID:  core.Anvil,
		From:     sender,
		To:       recipient,
		Asset:    "ETH",
		Amount:   mustUnits(t, "1000"),
		Decimals: 18,
	}
	fees := FeeQuote{
		BaseFee:           big.NewInt(1),
		PriorityFee:       big.NewInt(1),
		MaxFee:            big.NewInt(3),
		GasEstimate:       21_000,
		GasLimit:          25_200,
		GasUsed:           21_000,
		EffectiveGasPrice: big.NewInt(2),
		MaxTotalFeeWei:    big.NewInt(75_600),
	}
	// Fee paid = 21000 * 2 = 42000; total sender ETH debit = 42000 + 1000 = 43000.
	rBefore := AccountState{Address: recipient, ETH: big.NewInt(50), Tokens: map[core.Address]*big.Int{}}
	rAfter := AccountState{Address: recipient, ETH: big.NewInt(1_050), Tokens: map[core.Address]*big.Int{}}
	eff := Effects{
		SenderBefore: AccountState{
			Address: sender,
			ETH:     big.NewInt(1_000_000),
			Nonce:   3,
			Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(500), tst: big.NewInt(700)},
		},
		SenderAfter: AccountState{
			Address: sender,
			ETH:     big.NewInt(957_000),
			Nonce:   4,
			Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(500), tst: big.NewInt(700)},
		},
		RecipientBefore:  &rBefore,
		RecipientAfter:   &rAfter,
		RecipientsBefore: map[core.Address]AccountState{recipient: rBefore},
		RecipientsAfter:  map[core.Address]AccountState{recipient: rAfter},
	}
	if amsterdam {
		eff.RawLogs = []types.Log{makeTransferLog(registry.EIP7708System, sender, recipient, big.NewInt(1000))}
	}
	return pay, eff, fees
}

func cleanERC20Fixture(t *testing.T) (chain.Payment, Effects, FeeQuote) {
	t.Helper()
	sender, recipient, _, _, _, usdc, tst := testAddresses(t)
	pay := chain.Payment{
		ChainID:  core.Anvil,
		From:     sender,
		To:       recipient,
		Asset:    "USDC",
		Token:    usdc,
		Amount:   mustUnits(t, "10000000"),
		Decimals: 6,
	}
	fees := FeeQuote{
		BaseFee:           big.NewInt(1),
		PriorityFee:       big.NewInt(1),
		MaxFee:            big.NewInt(3),
		GasEstimate:       50_000,
		GasLimit:          60_000,
		GasUsed:           45_000,
		EffectiveGasPrice: big.NewInt(2),
		MaxTotalFeeWei:    big.NewInt(180_000),
	}
	// Fee paid = 45000 * 2 = 90000.
	rBefore := AccountState{Address: recipient, ETH: big.NewInt(50), Tokens: map[core.Address]*big.Int{usdc: big.NewInt(500)}}
	rAfter := AccountState{Address: recipient, ETH: big.NewInt(50), Tokens: map[core.Address]*big.Int{usdc: big.NewInt(10_000_500)}}
	eff := Effects{
		SenderBefore: AccountState{
			Address: sender,
			ETH:     big.NewInt(1_000_000),
			Nonce:   3,
			Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(50_000_000), tst: big.NewInt(700)},
		},
		SenderAfter: AccountState{
			Address: sender,
			ETH:     big.NewInt(910_000),
			Nonce:   4,
			Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(40_000_000), tst: big.NewInt(700)},
		},
		RecipientBefore:  &rBefore,
		RecipientAfter:   &rAfter,
		RecipientsBefore: map[core.Address]AccountState{recipient: rBefore},
		RecipientsAfter:  map[core.Address]AccountState{recipient: rAfter},
		RawLogs:          []types.Log{makeTransferLog(usdc, sender, recipient, big.NewInt(10_000_000))},
	}
	return pay, eff, fees
}

func TestQuoteFeesAndFeeCap(t *testing.T) {
	f, err := quoteFees(big.NewInt(10), big.NewInt(2), 21_001)
	if err != nil {
		t.Fatalf("quoteFees: %v", err)
	}
	// ceil(1.2 * 21001) = 25202; maxFee = 2*10 + 2 = 22; maxTotal = 25202 * 22 = 554444
	if f.GasLimit != 25_202 || f.MaxFee.Cmp(big.NewInt(22)) != 0 || f.MaxTotalFeeWei.Cmp(big.NewInt(554_444)) != 0 {
		t.Fatalf("unexpected fee quote: %+v", f)
	}
	if err := checkFeeCap(f, big.NewInt(554_444)); err != nil {
		t.Fatalf("exact fee cap rejected: %v", err)
	}
	if err := checkFeeCap(f, big.NewInt(554_443)); !errors.Is(err, ErrFeeCapExceeded) {
		t.Fatalf("exceeded fee cap got %v, want ErrFeeCapExceeded", err)
	}
	if err := checkFeeCap(f, big.NewInt(-1)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("negative fee cap got %v, want ErrInvalidRequest", err)
	}
	if _, err := quoteFees(big.NewInt(10), big.NewInt(1), 0); !errors.Is(err, ErrGasCap) {
		t.Fatalf("zero estimate got %v, want ErrGasCap", err)
	}
	// 13_981_013 * 1.2 = 16_777_215.6 -> ceil 16_777_216 == GasCap
	if _, err := quoteFees(big.NewInt(10), big.NewInt(1), 13_981_013); err != nil {
		t.Fatalf("max legal estimate rejected: %v", err)
	}
	if _, err := quoteFees(big.NewInt(10), big.NewInt(1), 13_981_014); !errors.Is(err, ErrGasCap) {
		t.Fatalf("over-cap estimate got %v, want ErrGasCap", err)
	}
}

func TestCheckEffectsSinglePaymentCleanAndFailures(t *testing.T) {
	_, recipient, recipient2, _, _, usdc, tst := testAddresses(t)

	for _, amsterdam := range []bool{false, true} {
		pay, eff, fees := cleanETHFixture(t, amsterdam)
		if diffs := CheckEffects(pay, core.Address{}, eff, fees, amsterdam); len(diffs) != 0 {
			t.Fatalf("clean ETH (amsterdam=%v) got diffs: %v", amsterdam, diffs)
		}
	}
	for _, amsterdam := range []bool{false, true} {
		pay, eff, fees := cleanERC20Fixture(t)
		if diffs := CheckEffects(pay, core.Address{}, eff, fees, amsterdam); len(diffs) != 0 {
			t.Fatalf("clean ERC20 (amsterdam=%v) got diffs: %v", amsterdam, diffs)
		}
	}

	// Contract recipient with pre-existing code may emit extra log on Amsterdam ETH (at index >= 1) and ERC-20.
	{
		pay, eff, fees := cleanETHFixture(t, true)
		eff.RecipientBefore.Code = []byte{0x60, 0x00}
		eff.RawLogs = append(eff.RawLogs, types.Log{Address: common.Address(recipient)})
		if diffs := CheckEffects(pay, core.Address{}, eff, fees, true); len(diffs) != 0 {
			t.Fatalf("contract recipient extra log after EIP-7708 log rejected: %v", diffs)
		}
	}

	cases := []struct {
		name      string
		amsterdam bool
		erc20     bool
		mutate    func(*Effects, *FeeQuote)
		wantKind  DifferenceKind
	}{
		{
			name: "sender_eth_off_by_one",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.SenderAfter.ETH = big.NewInt(956_999)
			},
			wantKind: KindSenderETH,
		},
		{
			name: "recipient_eth_off_by_one",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.RecipientAfter.ETH = big.NewInt(1_049)
			},
			wantKind: KindRecipient,
		},
		{
			name: "nonce_unchanged",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.SenderAfter.Nonce = 3
			},
			wantKind: KindSenderNonce,
		},
		{
			name: "nonce_jumped_by_two",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.SenderAfter.Nonce = 5
			},
			wantKind: KindSenderNonce,
		},
		{
			name: "sender_code_mutated",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.SenderAfter.Code = []byte{0xef, 0x01, 0x00}
			},
			wantKind: KindSenderCode,
		},
		{
			name: "hidden_other_token_drain_on_eth_payment",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.SenderAfter.Tokens[tst] = big.NewInt(699)
			},
			wantKind: KindSenderTokens,
		},
		{
			name:  "hidden_other_token_drain_on_erc20_payment",
			erc20: true,
			mutate: func(e *Effects, _ *FeeQuote) {
				e.SenderAfter.Tokens[tst] = big.NewInt(699)
			},
			wantKind: KindSenderTokens,
		},
		{
			name:  "fee_on_transfer_deflation_rns24",
			erc20: true,
			mutate: func(e *Effects, _ *FeeQuote) {
				// 10,000,000 debited from sender, only 9,999,999 credited to recipient.
				e.RecipientAfter.Tokens[usdc] = big.NewInt(10_000_499)
			},
			wantKind: KindRecipient,
		},
		{
			name:  "unrequested_approval_event_rns24",
			erc20: true,
			mutate: func(e *Effects, _ *FeeQuote) {
				e.RawLogs = append(e.RawLogs, makeApprovalLog(usdc, e.SenderBefore.Address, recipient2, big.NewInt(1_000_000_000)))
			},
			wantKind: KindLogs,
		},
		{
			name:      "amsterdam_missing_eip7708_log",
			amsterdam: true,
			mutate: func(e *Effects, _ *FeeQuote) {
				e.RawLogs = nil
			},
			wantKind: KindLogs,
		},
		{
			name:      "amsterdam_eip7708_log_not_at_index_0",
			amsterdam: true,
			mutate: func(e *Effects, _ *FeeQuote) {
				e.RecipientBefore.Code = []byte{0x60, 0x00}
				e.RawLogs = append([]types.Log{{Address: common.Address(recipient)}}, e.RawLogs...)
			},
			wantKind: KindLogs,
		},
		{
			name: "pre_amsterdam_unexpected_eip7708_log",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.RawLogs = []types.Log{makeTransferLog(registry.EIP7708System, e.SenderBefore.Address, recipient, big.NewInt(1000))}
			},
			wantKind: KindLogs,
		},
		{
			name: "eoa_recipient_extra_log_rejected",
			mutate: func(e *Effects, _ *FeeQuote) {
				e.RawLogs = []types.Log{{Address: common.Address(recipient)}}
			},
			wantKind: KindLogs,
		},
		{
			name:      "contract_recipient_unrelated_emitter_rejected",
			amsterdam: true,
			mutate: func(e *Effects, _ *FeeQuote) {
				e.RecipientBefore.Code = []byte{0x60, 0x00}
				e.RawLogs = append(e.RawLogs, types.Log{Address: common.Address(recipient2)})
			},
			wantKind: KindLogs,
		},
		{
			name: "gas_used_zero",
			mutate: func(_ *Effects, f *FeeQuote) {
				f.GasUsed = 0
			},
			wantKind: KindSenderETH,
		},
		{
			name: "gas_used_exceeds_limit",
			mutate: func(_ *Effects, f *FeeQuote) {
				f.GasUsed = f.GasLimit + 1
			},
			wantKind: KindSenderETH,
		},
		{
			name: "effective_gas_price_exceeds_max_fee",
			mutate: func(_ *Effects, f *FeeQuote) {
				f.EffectiveGasPrice = big.NewInt(4)
			},
			wantKind: KindSenderETH,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pay chain.Payment
			var eff Effects
			var fees FeeQuote
			if tc.erc20 {
				pay, eff, fees = cleanERC20Fixture(t)
			} else {
				pay, eff, fees = cleanETHFixture(t, tc.amsterdam)
			}
			tc.mutate(&eff, &fees)
			diffs := CheckEffects(pay, core.Address{}, eff, fees, tc.amsterdam)
			if !slices.Contains(Kinds(diffs), tc.wantKind) {
				t.Fatalf("CheckEffects kinds=%v (diffs=%v), want %s", Kinds(diffs), diffs, tc.wantKind)
			}
		})
	}
}

func TestCheckBatchAndRedemptionEffects(t *testing.T) {
	sender, recipient, recipient2, owner, session, usdc, tst := testAddresses(t)

	// 1. Atomic batch: ETH to recipient + USDC to recipient2 + extra ETH to recipient2 (3 legs).
	batchPayments := []chain.Payment{
		{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
		{ChainID: core.Anvil, From: sender, To: recipient2, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "500"), Decimals: 6},
		{ChainID: core.Anvil, From: sender, To: recipient2, Asset: "ETH", Amount: mustUnits(t, "2000"), Decimals: 18},
	}
	batchFees := FeeQuote{
		MaxFee:            big.NewInt(3),
		GasLimit:          150_000,
		GasUsed:           100_000,
		EffectiveGasPrice: big.NewInt(2), // fee = 200,000
	}
	designator := eip7702Designator(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	makeBatchEff := func() Effects {
		return Effects{
			SenderBefore: AccountState{
				Address: sender,
				ETH:     big.NewInt(1_000_000),
				Nonce:   5,
				Code:    designator,
				Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(2_000), tst: big.NewInt(900)},
			},
			SenderAfter: AccountState{
				Address: sender,
				ETH:     big.NewInt(797_000), // 1_000_000 - 3_000 - 200_000
				Nonce:   6,
				Code:    designator,
				Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(1_500), tst: big.NewInt(900)},
			},
			RecipientsBefore: map[core.Address]AccountState{
				recipient:  {Address: recipient, ETH: big.NewInt(10), Tokens: map[core.Address]*big.Int{}},
				recipient2: {Address: recipient2, ETH: big.NewInt(20), Tokens: map[core.Address]*big.Int{usdc: big.NewInt(100)}},
			},
			RecipientsAfter: map[core.Address]AccountState{
				recipient:  {Address: recipient, ETH: big.NewInt(1_010), Tokens: map[core.Address]*big.Int{}},
				recipient2: {Address: recipient2, ETH: big.NewInt(2_020), Tokens: map[core.Address]*big.Int{usdc: big.NewInt(600)}},
			},
			RawLogs: []types.Log{
				makeTransferLog(registry.EIP7708System, sender, recipient, big.NewInt(1000)),
				makeTransferLog(usdc, sender, recipient2, big.NewInt(500)),
				makeTransferLog(registry.EIP7708System, sender, recipient2, big.NewInt(2000)),
			},
		}
	}

	if diffs := CheckBatch(sender, batchPayments, makeBatchEff(), batchFees, true); len(diffs) != 0 {
		t.Fatalf("clean CheckBatch failed: %v", diffs)
	}
	// Out-of-order logs in batch must fail.
	outOfOrder := makeBatchEff()
	outOfOrder.RawLogs[0], outOfOrder.RawLogs[1] = outOfOrder.RawLogs[1], outOfOrder.RawLogs[0]
	if diffs := CheckBatch(sender, batchPayments, outOfOrder, batchFees, true); !slices.Contains(Kinds(diffs), KindLogs) {
		t.Fatalf("out-of-order batch logs accepted: %v", diffs)
	}
	// Hidden drain on the second token (DAI) in batch must fail.
	hiddenDrain := makeBatchEff()
	hiddenDrain.SenderAfter.Tokens[tst] = big.NewInt(899)
	if diffs := CheckBatch(sender, batchPayments, hiddenDrain, batchFees, true); !slices.Contains(Kinds(diffs), KindSenderTokens) {
		t.Fatalf("hidden DAI drain in batch accepted: %v", diffs)
	}

	// 2. Delegated redemption (Funder = owner, session key submits tx and pays gas only).
	redPayments := []chain.Payment{
		{ChainID: core.Anvil, From: owner, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
		{ChainID: core.Anvil, From: owner, To: recipient2, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "500"), Decimals: 6},
	}
	dm := registry.FrameworkAddress(registry.DelegationManager)
	nativeEnforcer := registry.FrameworkAddress(registry.NativeTokenPeriodTransferEnforcer)
	erc20Enforcer := registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer)

	makeRedEff := func() Effects {
		fb := AccountState{
			Address: owner,
			ETH:     big.NewInt(500_000),
			Nonce:   12,
			Code:    designator,
			Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(2_000), tst: big.NewInt(900)},
		}
		fa := AccountState{
			Address: owner,
			ETH:     big.NewInt(499_000), // owner ETH drops by 1000 (NO gas fee!)
			Nonce:   12,                  // owner nonce unchanged!
			Code:    designator,          // owner code unchanged!
			Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(1_500), tst: big.NewInt(900)},
		}
		return Effects{
			SenderBefore: AccountState{
				Address: session,
				ETH:     big.NewInt(1_000_000),
				Nonce:   1,
				Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(10), tst: big.NewInt(20)},
			},
			SenderAfter: AccountState{
				Address: session,
				ETH:     big.NewInt(800_000), // session ETH drops by gas fee (200_000) ONLY!
				Nonce:   2,
				Tokens:  map[core.Address]*big.Int{usdc: big.NewInt(10), tst: big.NewInt(20)},
			},
			FunderBefore: &fb,
			FunderAfter:  &fa,
			RecipientsBefore: map[core.Address]AccountState{
				recipient:  {Address: recipient, ETH: big.NewInt(10), Tokens: map[core.Address]*big.Int{}},
				recipient2: {Address: recipient2, ETH: big.NewInt(20), Tokens: map[core.Address]*big.Int{usdc: big.NewInt(100)}},
			},
			RecipientsAfter: map[core.Address]AccountState{
				recipient:  {Address: recipient, ETH: big.NewInt(1_010), Tokens: map[core.Address]*big.Int{}},
				recipient2: {Address: recipient2, ETH: big.NewInt(20), Tokens: map[core.Address]*big.Int{usdc: big.NewInt(600)}},
			},
			RawLogs: []types.Log{
				// Caveat enforcer log BEFORE EIP-7708 log is legal under a grant.
				{Address: common.Address(nativeEnforcer)},
				makeTransferLog(registry.EIP7708System, owner, recipient, big.NewInt(1000)),
				{Address: common.Address(dm)},
				{Address: common.Address(erc20Enforcer)},
				makeTransferLog(usdc, owner, recipient2, big.NewInt(500)),
				{Address: common.Address(dm)},
			},
		}
	}

	if diffs := CheckRedemption(session, owner, redPayments, makeRedEff(), batchFees, true); len(diffs) != 0 {
		t.Fatalf("clean CheckRedemption failed: %v", diffs)
	}

	// Owner nonce changed -> fail.
	badOwnerNonce := makeRedEff()
	badOwnerNonce.FunderAfter.Nonce = 13
	if diffs := CheckRedemption(session, owner, redPayments, badOwnerNonce, batchFees, true); !slices.Contains(Kinds(diffs), KindSenderNonce) {
		t.Fatalf("owner nonce change accepted: %v", diffs)
	}
	// Owner code changed -> fail.
	badOwnerCode := makeRedEff()
	badOwnerCode.FunderAfter.Code = nil
	if diffs := CheckRedemption(session, owner, redPayments, badOwnerCode, batchFees, true); !slices.Contains(Kinds(diffs), KindSenderCode) {
		t.Fatalf("owner code change accepted: %v", diffs)
	}
	// Session key token moved -> fail.
	badSessionTok := makeRedEff()
	badSessionTok.SenderAfter.Tokens[usdc] = big.NewInt(9)
	if diffs := CheckRedemption(session, owner, redPayments, badSessionTok, batchFees, true); !slices.Contains(Kinds(diffs), KindSenderTokens) {
		t.Fatalf("session token movement accepted: %v", diffs)
	}
	// Owner hidden drain on the second token (DAI) -> fail.
	badOwnerDrain := makeRedEff()
	badOwnerDrain.FunderAfter.Tokens[tst] = big.NewInt(899)
	if diffs := CheckRedemption(session, owner, redPayments, badOwnerDrain, batchFees, true); !slices.Contains(Kinds(diffs), KindSenderTokens) {
		t.Fatalf("owner DAI drain accepted: %v", diffs)
	}
	// Unknown non-framework contract log under grant -> fail.
	badLog := makeRedEff()
	badLog.RawLogs = append(badLog.RawLogs, types.Log{Address: common.Address(tst)})
	if diffs := CheckRedemption(session, owner, redPayments, badLog, batchFees, true); !slices.Contains(Kinds(diffs), KindLogs) {
		t.Fatalf("non-framework log under grant accepted: %v", diffs)
	}
}

func TestExportedCheckLogsAndDecodeLogs(t *testing.T) {
	sender, recipient, recipient2, _, _, usdc, _ := testAddresses(t)

	ethPay := chain.Payment{
		ChainID:  core.Sepolia,
		From:     sender,
		To:       recipient,
		Asset:    "ETH",
		Amount:   mustUnits(t, "5000"),
		Decimals: 18,
	}
	ethLog := makeTransferLog(registry.EIP7708System, sender, recipient, big.NewInt(5000))

	if diffs := CheckLogs(ethPay, []types.Log{ethLog}, false, true); len(diffs) != 0 {
		t.Fatalf("CheckLogs clean Amsterdam ETH failed: %v", diffs)
	}
	if diffs := CheckLogs(ethPay, nil, false, false); len(diffs) != 0 {
		t.Fatalf("CheckLogs clean pre-Amsterdam ETH failed: %v", diffs)
	}
	if diffs := CheckLogs(ethPay, []types.Log{{Address: common.Address(recipient)}, ethLog}, true, true); len(diffs) == 0 {
		t.Fatal("CheckLogs accepted EIP-7708 log at index 1")
	}
	if diffs := CheckLogs(ethPay, []types.Log{ethLog, {Address: common.Address(recipient)}}, true, true); len(diffs) != 0 {
		t.Fatalf("CheckLogs rejected contract recipient extra log at index 1: %v", diffs)
	}
	if diffs := CheckLogs(ethPay, []types.Log{ethLog, {Address: common.Address(recipient)}}, false, true); len(diffs) == 0 {
		t.Fatal("CheckLogs accepted extra log from EOA recipient")
	}

	usdcPay := chain.Payment{
		ChainID:  core.Anvil,
		From:     sender,
		To:       recipient,
		Asset:    "USDC",
		Token:    usdc,
		Amount:   mustUnits(t, "100"),
		Decimals: 6,
	}
	tokLog := makeTransferLog(usdc, sender, recipient, big.NewInt(100))
	if diffs := CheckLogs(usdcPay, []types.Log{tokLog}, false, true); len(diffs) != 0 {
		t.Fatalf("CheckLogs clean ERC-20 failed: %v", diffs)
	}
	if diffs := CheckLogs(usdcPay, []types.Log{tokLog, makeApprovalLog(usdc, sender, recipient2, big.NewInt(1))}, true, true); len(diffs) == 0 {
		t.Fatal("CheckLogs accepted extra Approval log from paid token")
	}

	// Malformed Transfer log: dirty high bytes in topic 1.
	badTopic := common.BytesToHash(sender[:])
	badTopic[0] = 0x01
	malformed := types.Log{
		Address: common.Address(usdc),
		Topics:  []common.Hash{common.Hash(registry.TopicTransfer), badTopic, common.BytesToHash(recipient[:])},
		Data:    make([]byte, 32),
	}
	if _, err := DecodeLogs([]types.Log{malformed}); err == nil {
		t.Fatal("DecodeLogs accepted dirty address padding in Transfer topic")
	}
	if diffs := CheckLogs(usdcPay, []types.Log{malformed}, true, false); len(diffs) == 0 {
		t.Fatal("CheckLogs accepted malformed Transfer log")
	}

	// Malformed Transfer log: wrong data length.
	shortData := makeTransferLog(usdc, sender, recipient, big.NewInt(100))
	shortData.Data = []byte{0x01, 0x02}
	if _, err := DecodeLogs([]types.Log{shortData}); err == nil {
		t.Fatal("DecodeLogs accepted short Transfer data")
	}
}

// stethFixture is cleanERC20Fixture paying amount stETH, where the sender's balance drops
// by drop and the recipient's rises by gain.
func stethFixture(t *testing.T, amount, drop, gain int64) (chain.Payment, Effects, FeeQuote) {
	t.Helper()
	pay, eff, fees := cleanERC20Fixture(t)
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	steth := protocols.Lido.StETH
	usdc := pay.Token
	pay.Asset, pay.Token, pay.Decimals, pay.Amount = "stETH", steth, 18, mustUnits(t, big.NewInt(amount).String())
	for _, s := range []*AccountState{&eff.SenderBefore, &eff.SenderAfter} {
		s.Tokens[steth] = s.Tokens[usdc]
		delete(s.Tokens, usdc)
	}
	eff.SenderBefore.Tokens[steth] = big.NewInt(1_000_000)
	eff.SenderAfter.Tokens[steth] = big.NewInt(1_000_000 - drop)
	before := AccountState{Address: pay.To, ETH: big.NewInt(50), Tokens: map[core.Address]*big.Int{steth: big.NewInt(500)}}
	after := AccountState{Address: pay.To, ETH: big.NewInt(50), Tokens: map[core.Address]*big.Int{steth: big.NewInt(500 + gain)}}
	eff.RecipientBefore, eff.RecipientAfter = &before, &after
	eff.RecipientsBefore, eff.RecipientsAfter = map[core.Address]AccountState{pay.To: before}, map[core.Address]AccountState{pay.To: after}
	eff.RawLogs = []types.Log{makeTransferLog(steth, pay.From, pay.To, big.NewInt(amount))}
	return pay, eff, fees
}

// A stETH transfer moves shares, so its balances can move up to 2 wei less than its
// amount. Only stETH gets this bound, and the recipient must gain something.
func TestStETHPaymentShortfall(t *testing.T) {
	for _, tc := range []struct {
		name               string
		amount, drop, gain int64
		ok                 bool
	}{
		{"exact", 1_000, 1_000, 1_000, true},
		{"recipient 1 wei short", 1_000, 1_000, 999, true},
		{"recipient 2 wei short", 1_000, 1_000, 998, true},
		{"recipient 3 wei short", 1_000, 1_000, 997, false},
		{"sender drops 2 wei less", 1_000, 998, 998, true},
		{"sender drops 3 wei less", 1_000, 997, 998, false},
		{"sender drops more than the amount", 1_000, 1_001, 1_000, false},
		{"recipient gains more than the amount", 1_000, 1_000, 1_001, false},
		{"zero gain on a 2 wei payment", 2, 2, 0, false},
		{"1 wei gain on a 2 wei payment", 2, 2, 1, true},
	} {
		pay, eff, fees := stethFixture(t, tc.amount, tc.drop, tc.gain)
		single := CheckEffects(pay, core.Address{}, eff, fees, false)
		batch := CheckBatch(pay.From, []chain.Payment{pay}, eff, fees, false)
		fallback := checkRPCV1Effects(pay.From, core.Address{}, []chain.Payment{pay}, eff, fees, false)
		if tc.ok != (len(single) == 0) || tc.ok != (len(batch) == 0) || tc.ok != (len(fallback) == 0) {
			t.Errorf("%s: single %v, batch %v, eth_simulateV1 %v, want ok %v", tc.name, single, batch, fallback, tc.ok)
		}
	}
	// Every other token stays exact.
	pay, eff, fees := cleanERC20Fixture(t)
	eff.RecipientAfter.Tokens[pay.Token] = new(big.Int).Sub(eff.RecipientAfter.Tokens[pay.Token], big.NewInt(1))
	eff.RecipientsAfter[pay.To] = *eff.RecipientAfter
	if diffs := CheckEffects(pay, core.Address{}, eff, fees, false); len(diffs) == 0 {
		t.Fatal("a USDC payment 1 wei short passed")
	}
}

// A swap passes when the sender pays exactly the amount and fee and gets
// at least the minimum, and fails on less out or another token moving.
func TestCheckSwap(t *testing.T) {
	token, other := core.Address{0x0a}, core.Address{0x0b}
	pay := chain.Payment{Asset: "ETH", Amount: core.UnitsFromUint64(100)}
	fees := FeeQuote{GasLimit: 30, GasUsed: 21, EffectiveGasPrice: big.NewInt(2)}
	state := func(eth, nonce int64, got, moved int64) AccountState {
		return AccountState{ETH: big.NewInt(eth), Nonce: uint64(nonce), Tokens: map[core.Address]*big.Int{token: big.NewInt(got), other: big.NewInt(moved)}}
	}
	before := state(1000, 7, 5, 9)
	for name, c := range map[string]struct {
		after AccountState
		kind  DifferenceKind
	}{
		"exact":          {state(1000-100-42, 8, 5+50, 9), ""},
		"less than min":  {state(1000-100-42, 8, 5+49, 9), KindSenderAsset},
		"other moved":    {state(1000-100-42, 8, 5+50, 8), KindSenderTokens},
		"more ETH spent": {state(1000-101-42, 8, 5+50, 9), KindSenderETH},
	} {
		d := CheckSwap(pay, Swap{Token: token, MinOut: big.NewInt(50)}, Effects{SenderBefore: before, SenderAfter: c.after}, fees)
		if kinds := len(d); (c.kind == "") != (kinds == 0) || (kinds > 0 && d[0].Kind != c.kind) {
			t.Errorf("%s: %v", name, d)
		}
	}
}

// A payment's maximum fee has room for the High gas speed's doubled tip.
func TestQuotePaymentFeesCoverTheDoubledTip(t *testing.T) {
	f, err := quotePaymentFees(big.NewInt(8), big.NewInt(1_000_000_000), 50_000)
	if err != nil {
		t.Fatal(err)
	}
	if f.MaxFee.Cmp(big.NewInt(2_000_000_016)) != 0 || f.MaxTotalFeeWei.Cmp(new(big.Int).Mul(big.NewInt(60_000), f.MaxFee)) != 0 {
		t.Fatalf("MaxFee = %s, MaxTotalFeeWei = %s", f.MaxFee, f.MaxTotalFeeWei)
	}
}
