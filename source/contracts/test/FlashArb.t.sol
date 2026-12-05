// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

import "../src/FlashArb.sol";

interface Vm { function prank(address) external; function expectRevert() external; }

contract FlashArbTest {
    Vm constant vm = Vm(address(uint160(uint256(keccak256("hevm cheat code")))));
    FlashArb receiver;
    address owner = address(0xBEEF);

    function setUp() public { receiver = new FlashArb(owner); }

    function testOnlyOwnerCanRun() public {
        FlashArb.Plan memory p = FlashArb.Plan(FlashArb.Source.Balancer, 0, address(1), 1, 100, 500, 1, 1, block.timestamp + 1);
        vm.prank(address(0xCAFE)); vm.expectRevert(); receiver.run(p);
    }

    function testDirectBalancerCallbackReverts() public {
        address[] memory tokens = new address[](1); tokens[0] = address(1);
        uint256[] memory values = new uint256[](1); values[0] = 1;
        vm.expectRevert(); receiver.receiveFlashLoan(tokens, values, values, "");
    }

    function testDirectUniswapCallbackReverts() public {
        vm.expectRevert(); receiver.uniswapV3FlashCallback(1, 0, "");
    }
}

