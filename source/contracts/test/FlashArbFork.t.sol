// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import "../src/FlashArb.sol";

interface VmFork {
    function deal(address to, uint256 give) external;
    function prank(address) external;
    function expectRevert() external;
}
interface IWETH is IERC20 { function deposit() external payable; }

interface IQuoterV2 {
    struct QuoteParams { address tokenIn; address tokenOut; uint256 amountIn; uint24 fee; uint160 sqrtPriceLimitX96; }
    function quoteExactInputSingle(QuoteParams calldata) external returns (uint256 amountOut, uint160, uint32, uint256);
}

contract FlashArbForkTest {
    VmFork constant vm = VmFork(address(uint160(uint256(keccak256("hevm cheat code")))));
    address constant VAULT = 0xBA12222222228d8Ba445958a75a0704d566BF2C8;
    address constant ROUTER = 0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E;
    address constant QUOTER = 0xEd1f6473345F45b75F8179591dd5bA1888cf2FB3;
    address constant USDC = 0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238;
    address constant WETH = 0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14;
    address constant LOAN_POOL_100 = 0xFeEd501c2B21D315F04946F85fC6416B640240b5;
    uint24 constant BUY_FEE = 500;
    uint24 constant SELL_FEE = 3000;
    uint256 constant LOAN = 1_000e6;
    address constant OWNER = address(0xBEEF);

    event log_string(string);
    event log_named_address(string key, address val);
    event log_named_uint(string key, uint256 val);

    FlashArb receiver;
	bool forkAvailable;
	receive() external payable {}

    function setUp() public {
		forkAvailable = USDC.code.length != 0 && ROUTER.code.length != 0;
        bytes32 salt = bytes32(uint256(uint160(OWNER)));
        bytes32 initHash = keccak256(abi.encodePacked(type(FlashArb).creationCode, abi.encode(OWNER)));
        address expected = address(uint160(uint256(keccak256(abi.encodePacked(bytes1(0xff), address(this), salt, initHash)))));
        receiver = new FlashArb{salt: salt}(OWNER);
        require(address(receiver) == expected && receiver.owner() == OWNER, "create2");
        emit log_named_address("receiver", address(receiver));
    }

    function testForkBalancerProfitableRun() public {
		if (!forkAvailable) return;
		_seedGap();
        (uint256 mid, uint256 out) = _routeQuote(LOAN, BUY_FEE, SELL_FEE);
        uint256 minProfit = (out - LOAN) * 99 / 100;
        uint256 ownerBefore = IERC20(USDC).balanceOf(OWNER);
        uint256 vaultBefore = IERC20(USDC).balanceOf(VAULT);
        vm.prank(OWNER);
        receiver.run(_plan(FlashArb.Source.Balancer, 0, mid, minProfit));
        uint256 profit = IERC20(USDC).balanceOf(OWNER) - ownerBefore;
        require(profit >= minProfit, "owner profit");
        require(IERC20(USDC).balanceOf(VAULT) == vaultBefore, "vault repayment");
        _assertClean();
        _record("balancer", LOAN, profit, 0);
    }

    function testForkUniswapProfitableRun() public {
		if (!forkAvailable) return;
		_seedGap();
        (uint256 mid, uint256 out) = _routeQuote(LOAN, BUY_FEE, SELL_FEE);
        uint256 fee = _flashFee(LOAN, 100);
        uint256 minProfit = (out - LOAN - fee) * 99 / 100;
        uint256 ownerBefore = IERC20(USDC).balanceOf(OWNER);
        uint256 poolBefore = IERC20(USDC).balanceOf(LOAN_POOL_100);
        vm.prank(OWNER);
        receiver.run(_plan(FlashArb.Source.Uniswap, 100, mid, minProfit));
        uint256 profit = IERC20(USDC).balanceOf(OWNER) - ownerBefore;
        require(profit >= minProfit, "owner profit");
        require(IERC20(USDC).balanceOf(LOAN_POOL_100) == poolBefore + fee, "pool amount plus fee");
        _assertClean();
        _record("uniswap", LOAN, profit, fee);
    }

    function testForkUnmodifiedQuotesRecordBestOrNoOpportunity() public {
		if (!forkAvailable) return;
        uint24[4] memory fees = [uint24(100), 500, 3000, 10000];
        uint256 best; uint256 bestOut; uint24 bestBuy; uint24 bestSell;
        for (uint256 i; i < fees.length; ++i) for (uint256 j; j < fees.length; ++j) {
            if (i == j) continue;
            try IQuoterV2(QUOTER).quoteExactInputSingle(IQuoterV2.QuoteParams(USDC, WETH, LOAN, fees[i], 0)) returns (uint256 mid, uint160, uint32, uint256) {
                try IQuoterV2(QUOTER).quoteExactInputSingle(IQuoterV2.QuoteParams(WETH, USDC, mid, fees[j], 0)) returns (uint256 out, uint160, uint32, uint256) {
                    if (out > bestOut) { bestOut = out; bestBuy = fees[i]; bestSell = fees[j]; }
                    if (out > LOAN && out - LOAN > best) { best = out - LOAN; }
                } catch {}
            } catch {}
        }
        emit log_named_uint("best_buy_fee", bestBuy); emit log_named_uint("best_sell_fee", bestSell);
        if (best == 0) { emit log_string("no opportunity"); emit log_named_uint("best_out_usdc_base_units", bestOut); emit log_named_uint("best_net_loss_usdc_base_units", LOAN - bestOut); }
        else { emit log_string("best opportunity"); emit log_named_uint("best_net_usdc_base_units", best); }
    }

    function testForkMinProfitRevertsWithoutMovingFunds() public {
		if (!forkAvailable) return;
		_seedGap();
        (uint256 mid, uint256 out) = _routeQuote(LOAN, BUY_FEE, SELL_FEE);
        uint256 ownerBefore = IERC20(USDC).balanceOf(OWNER);
        uint256 vaultBefore = IERC20(USDC).balanceOf(VAULT);
        vm.prank(OWNER); vm.expectRevert();
        receiver.run(_plan(FlashArb.Source.Balancer, 0, mid, out - LOAN + 1));
        require(IERC20(USDC).balanceOf(OWNER) == ownerBefore, "owner moved");
        require(IERC20(USDC).balanceOf(VAULT) == vaultBefore, "vault moved");
        _assertClean();
    }

    function _seedGap() private {
        uint256 seed = 25 ether;
        vm.deal(address(this), seed);
        IWETH(WETH).deposit{value: seed}();
        IERC20(WETH).approve(ROUTER, seed);
        IRouter(ROUTER).exactInputSingle(IRouter.Params(WETH, USDC, BUY_FEE, address(this), seed, 1, 0));
        IERC20(WETH).approve(ROUTER, 0);
    }

    function _routeQuote(uint256 amount, uint24 buy, uint24 sell) private returns (uint256 mid, uint256 out) {
        (mid,,,) = IQuoterV2(QUOTER).quoteExactInputSingle(IQuoterV2.QuoteParams(USDC, WETH, amount, buy, 0));
        (out,,,) = IQuoterV2(QUOTER).quoteExactInputSingle(IQuoterV2.QuoteParams(WETH, USDC, mid, sell, 0));
        require(out > amount + _flashFee(amount, 100), "seed did not create opportunity");
    }

    function _plan(FlashArb.Source source, uint24 loanFee, uint256 mid, uint256 minProfit) private view returns (FlashArb.Plan memory) {
        return FlashArb.Plan(source, loanFee, USDC, LOAN, BUY_FEE, SELL_FEE, mid * 999 / 1000, minProfit, block.timestamp + 1);
    }

    function _assertClean() private view {
        require(IERC20(USDC).balanceOf(address(receiver)) == 0, "USDC residue");
        require(IERC20(WETH).balanceOf(address(receiver)) == 0, "WETH residue");
        require(_allowance(USDC) == 0 && _allowance(WETH) == 0, "allowance residue");
    }

    function _allowance(address token) private view returns (uint256 value) {
        (bool ok, bytes memory raw) = token.staticcall(abi.encodeWithSignature("allowance(address,address)", address(receiver), ROUTER));
        require(ok && raw.length == 32, "allowance read"); return abi.decode(raw,(uint256));
    }

    function _flashFee(uint256 amount, uint24 fee) private pure returns (uint256) { return (amount * fee + 999_999) / 1_000_000; }
    function _record(string memory source, uint256 amount, uint256 profit, uint256 fee) private {
        emit log_string(source); emit log_named_uint("amount_usdc_base_units", amount); emit log_named_uint("profit_usdc_base_units", profit); emit log_named_uint("loan_fee_usdc_base_units", fee);
    }
}
