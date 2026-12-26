// SPDX-License-Identifier: MIT
pragma solidity 0.9.0;

/// @title LedgerGatePay
/// @notice Collects testnet ETH against off-chain payment references.
/// @dev For demonstration on test networks only. A reference may be paid more than once
/// (partial payments); the service sums the events. Rejecting repeats on chain would let
/// anyone block a payment by sending 1 wei with its reference first.
contract LedgerGatePay {
    address public immutable owner;

    event PaymentReceived(bytes32 indexed reference_, address indexed payer, uint256 amount);
    event Withdrawn(address indexed to, uint256 amount);

    error NothingSent();
    error NotOwner();
    error TransferFailed();

    constructor() {
        owner = msg.sender;
    }

    function pay(bytes32 reference_) external payable {
        if (msg.value == 0) revert NothingSent();
        emit PaymentReceived(reference_, msg.sender, msg.value);
    }

    function withdraw(address payable to) external {
        if (msg.sender != owner) revert NotOwner();
        uint256 amount = address(this).balance;
        emit Withdrawn(to, amount);
        (bool sent,) = to.call{value: amount}("");
        if (!sent) revert TransferFailed();
    }
}
