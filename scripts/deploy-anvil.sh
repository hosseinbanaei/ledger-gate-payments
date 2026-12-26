#!/bin/sh
# Deploys the contract to the private Anvil chain from one of its unlocked accounts.
set -e
RPC=http://anvil:8545
ADDRESS=0x5FbDB2315678afecb367f032d93F642f64180aa3
DEPLOYER=0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266

until cast block-number --rpc-url "$RPC" >/dev/null 2>&1; do sleep 1; done
if [ "$(cast code "$ADDRESS" --rpc-url "$RPC")" != "0x" ]; then
    exit 0
fi
cp -r /contracts/foundry.toml /contracts/src .
forge create src/LedgerGatePay.sol:LedgerGatePay --rpc-url "$RPC" --unlocked --from "$DEPLOYER" --broadcast
