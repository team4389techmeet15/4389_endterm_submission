// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import "../src/FlashArb.sol";

interface VmDust {
    function etch(address target, bytes calldata code) external;
    function prank(address) external;
}

// MockToken is a minimal ERC-20 that the test places at the pinned USDC and WETH addresses.
contract MockToken {
    mapping(address => uint256) public balanceOf;
    function mint(address to, uint256 v) external { balanceOf[to] += v; }
    function approve(address, uint256) external pure returns (bool) { return true; }
    function transfer(address to, uint256 v) external returns (bool) {
        balanceOf[msg.sender] -= v; balanceOf[to] += v; return true;
    }
    // The mock router pulls the input by burning it from the caller.
    function burnFrom(address from, uint256 v) external { balanceOf[from] -= v; }
}

// MockVault lends with no fee, as the Balancer Vault does, and checks the repayment.
contract MockVault {
    function flashLoan(address recipient, address[] calldata tokens, uint256[] calldata amounts, bytes calldata data) external {
        MockToken(tokens[0]).mint(recipient, amounts[0]);
        uint256[] memory fees = new uint256[](1);
        FlashArb(recipient).receiveFlashLoan(tokens, amounts, fees, data);
        require(MockToken(tokens[0]).balanceOf(address(this)) >= amounts[0], "not repaid");
    }
}

// MockRouter swaps at a fixed 10% gain per leg, so a USDC to WETH to USDC round trip is profitable.
contract MockRouter {
    function exactInputSingle(IRouter.Params calldata p) external payable returns (uint256 out) {
        MockToken(p.tokenIn).burnFrom(msg.sender, p.amountIn);
        out = p.amountIn * 110 / 100;
        require(out >= p.amountOutMinimum, "slippage");
        MockToken(p.tokenOut).mint(p.recipient, out);
    }
}

contract FlashArbDustTest {
    VmDust constant vm = VmDust(address(uint160(uint256(keccak256("hevm cheat code")))));
    address constant VAULT = 0xBA12222222228d8Ba445958a75a0704d566BF2C8;
    address constant ROUTER = 0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E;
    address constant USDC = 0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238;
    address constant WETH = 0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14;
    address constant OWNER = address(0xBEEF);
    FlashArb receiver;

    function setUp() public {
        vm.etch(USDC, address(new MockToken()).code);
        vm.etch(WETH, address(new MockToken()).code);
        vm.etch(VAULT, address(new MockVault()).code);
        vm.etch(ROUTER, address(new MockRouter()).code);
        receiver = new FlashArb(OWNER);
    }

    // Before the fix, a run reverted with "residue" once anyone sent the receiver any USDC or WETH.
    function testDustFromAnyoneDoesNotBlockARun() public {
        MockToken(USDC).mint(address(receiver), 7);
        MockToken(WETH).mint(address(receiver), 3);
        FlashArb.Plan memory p = FlashArb.Plan(FlashArb.Source.Balancer, 0, USDC, 1_000, 500, 3000, 1, 1, block.timestamp + 1);
        vm.prank(OWNER);
        receiver.run(p);
        // 1,000 USDC becomes 1,100 WETH and then 1,210 USDC: 210 profit plus the 7 of dust go to the owner.
        require(MockToken(USDC).balanceOf(OWNER) == 217, "owner USDC");
        require(MockToken(WETH).balanceOf(OWNER) == 3, "owner WETH");
        require(MockToken(USDC).balanceOf(address(receiver)) == 0 && MockToken(WETH).balanceOf(address(receiver)) == 0, "receiver not empty");
    }
}
