// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

interface IERC20 { function balanceOf(address) external view returns (uint256); function approve(address,uint256) external returns (bool); function transfer(address,uint256) external returns (bool); }
interface IVault { function flashLoan(address,address[] calldata,uint256[] calldata,bytes calldata) external; }
interface IPool { function flash(address,uint256,uint256,bytes calldata) external; }
interface IRouter {
    struct Params { address tokenIn; address tokenOut; uint24 fee; address recipient; uint256 amountIn; uint256 amountOutMinimum; uint160 sqrtPriceLimitX96; }
    function exactInputSingle(Params calldata) external payable returns (uint256);
}

/// @notice Single-user Sepolia flash-arbitrage receiver approved by DA-87.
contract FlashArb {
    address constant VAULT = 0xBA12222222228d8Ba445958a75a0704d566BF2C8;
    address constant ROUTER = 0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E;
    address constant USDC = 0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238;
    address constant WETH = 0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14;
    bytes32 constant ACTIVE = keccak256("FlashArb.active");
    address public immutable owner;
    enum Source { Balancer, Uniswap }
    struct Plan { Source source; uint24 loanFee; address borrowToken; uint256 amount; uint24 buyFee; uint24 sellFee; uint256 minMid; uint256 minProfit; uint256 deadline; }

    constructor(address owner_) { require(owner_ != address(0), "owner"); owner = owner_; }

    function run(Plan calldata p) external {
        require(msg.sender == owner && block.timestamp <= p.deadline && p.amount > 0 && p.minMid > 0 && p.minProfit > 0, "plan");
        require((p.borrowToken == USDC || p.borrowToken == WETH) && validFee(p.buyFee) && validFee(p.sellFee) && p.buyFee != p.sellFee, "venue");
        if (p.source == Source.Balancer) require(p.loanFee == 0, "loan fee");
        else require(validFee(p.loanFee) && p.loanFee != p.buyFee && p.loanFee != p.sellFee, "loan pool");
        bytes memory data = abi.encode(p);
        bytes32 activeHash = keccak256(data);
        bytes32 slot = ACTIVE;
        assembly { tstore(slot, activeHash) }
        if (p.source == Source.Balancer) {
            address[] memory tokens = new address[](1); tokens[0] = p.borrowToken;
            uint256[] memory amounts = new uint256[](1); amounts[0] = p.amount;
            IVault(VAULT).flashLoan(address(this), tokens, amounts, data);
        } else {
            address pool = poolFor(p.loanFee);
            IPool(pool).flash(address(this), p.borrowToken == USDC ? p.amount : 0, p.borrowToken == WETH ? p.amount : 0, data);
        }
        assembly { tstore(slot, 0) }
        // Anyone can send tokens to this predictable address, so a balance check would let them block
        // every run. Any leftover goes to the owner instead, and the receiver still ends each run empty.
        sweep(USDC);
        sweep(WETH);
    }

    function sweep(address token) private {
        uint256 left = IERC20(token).balanceOf(address(this));
        if (left > 0) require(IERC20(token).transfer(owner, left), "sweep");
    }

    function receiveFlashLoan(address[] calldata tokens, uint256[] calldata amounts, uint256[] calldata fees, bytes calldata data) external {
        Plan memory p = abi.decode(data, (Plan));
        require(msg.sender == VAULT && p.source == Source.Balancer && tokens.length == 1 && amounts.length == 1 && fees.length == 1, "callback");
        require(tokens[0] == p.borrowToken && amounts[0] == p.amount && fees[0] == 0 && active(data), "terms");
        settle(p, fees[0], VAULT);
    }

    function uniswapV3FlashCallback(uint256 fee0, uint256 fee1, bytes calldata data) external {
        Plan memory p = abi.decode(data, (Plan));
        require(p.source == Source.Uniswap && msg.sender == poolFor(p.loanFee) && active(data), "callback");
        uint256 fee = p.borrowToken == USDC ? fee0 : fee1;
        require((p.borrowToken == USDC ? fee1 : fee0) == 0, "fee side");
        settle(p, fee, msg.sender);
    }

    function settle(Plan memory p, uint256 fee, address lender) private {
        address other = p.borrowToken == USDC ? WETH : USDC;
        require(IERC20(p.borrowToken).approve(ROUTER, p.amount), "approve1");
        uint256 mid = IRouter(ROUTER).exactInputSingle(IRouter.Params(p.borrowToken, other, p.buyFee, address(this), p.amount, p.minMid, 0));
        require(IERC20(p.borrowToken).approve(ROUTER, 0) && IERC20(other).approve(ROUTER, mid), "approve2");
        IRouter(ROUTER).exactInputSingle(IRouter.Params(other, p.borrowToken, p.sellFee, address(this), mid, p.amount + fee + p.minProfit, 0));
        require(IERC20(other).approve(ROUTER, 0), "reset");
        uint256 balance = IERC20(p.borrowToken).balanceOf(address(this));
        require(balance >= p.amount + fee + p.minProfit, "profit");
        require(IERC20(p.borrowToken).transfer(lender, p.amount + fee), "repay");
        require(IERC20(p.borrowToken).transfer(owner, balance - p.amount - fee), "profit transfer");
    }

    function active(bytes calldata data) private view returns (bool ok) { bytes32 value; bytes32 slot = ACTIVE; assembly { value := tload(slot) } return value == keccak256(data); }
    function validFee(uint24 f) private pure returns (bool) { return f == 100 || f == 500 || f == 3000 || f == 10000; }
    function poolFor(uint24 f) private pure returns (address) {
        if (f == 100) return 0xFeEd501c2B21D315F04946F85fC6416B640240b5;
        if (f == 500) return 0x3289680dD4d6C10bb19b899729cda5eEF58AEfF1;
        if (f == 3000) return 0x6Ce0896eAE6D4BD668fDe41BB784548fb8F59b50;
        if (f == 10000) return 0x6418EEC70f50913ff0d756B48d32Ce7C02b47C47;
        revert("fee");
    }
}

