// SPDX-License-Identifier: MIT
pragma solidity 0.9.0;

import {LedgerGatePay} from "../src/LedgerGatePay.sol";

contract Stranger {
    function withdraw(LedgerGatePay target) external {
        target.withdraw(payable(address(this)));
    }
}

contract LedgerGatePayTest {
    LedgerGatePay private target = new LedgerGatePay();

    receive() external payable {}

    function testPayHoldsFunds() public {
        target.pay{value: 1 ether}(bytes32("order-1"));
        require(address(target).balance == 1 ether, "not held");
    }

    function testFuzzPartialPaymentsAccumulate(uint64 a, uint64 b) public {
        if (a == 0 || b == 0) return;
        target.pay{value: a}(bytes32("order-1"));
        target.pay{value: b}(bytes32("order-1"));
        require(address(target).balance == uint256(a) + b, "wrong total");
    }

    function testRejectsZeroValue() public {
        try target.pay(bytes32("order-1")) {
            revert("accepted");
        } catch (bytes memory reason) {
            require(bytes4(reason) == LedgerGatePay.NothingSent.selector, "wrong error");
        }
    }

    function testOnlyOwnerWithdraws() public {
        target.pay{value: 1 ether}(bytes32("order-1"));
        Stranger stranger = new Stranger();
        try stranger.withdraw(target) {
            revert("stranger withdrew");
        } catch (bytes memory reason) {
            require(bytes4(reason) == LedgerGatePay.NotOwner.selector, "wrong error");
        }
        uint256 before = address(this).balance;
        target.withdraw(payable(address(this)));
        require(address(this).balance == before + 1 ether, "owner not paid");
    }
}
