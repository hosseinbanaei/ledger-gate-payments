package chain

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testContract = "0x5fbdb2315678afecb367f032d93f642f64180aa3"

// rpcServer answers each method with a fixed result and records the parameters.
func rpcServer(t *testing.T, results map[string]any, seen map[string]json.RawMessage) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params json.RawMessage
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if seen != nil {
			seen[req.Method] = req.Params
		}
		result, ok := results[req.Method]
		if !ok {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"no method"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestEVMClient(t *testing.T) {
	wei := big.NewInt(2_500_000_001)
	data := Hex(wei.FillBytes(make([]byte, 32)))
	seen := map[string]json.RawMessage{}
	url := rpcServer(t, map[string]any{
		"eth_chainId":     "0x7a69",
		"eth_getCode":     "0x6001",
		"eth_blockNumber": "0x10",
		"eth_getLogs": []map[string]any{
			{"data": data, "blockNumber": "0x7", "transactionHash": "0xaa"},
			{"data": data, "blockNumber": "0x8", "transactionHash": "0xbb", "removed": true},
		},
		"eth_accounts":        []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"},
		"eth_sendTransaction": "0xcc",
	}, seen)

	e, err := Dial(t.Context(), RailAnvil, url, testContract)
	if err != nil {
		t.Fatal(err)
	}
	if e.Contract() != "0x5FbDB2315678afecb367f032d93F642f64180aa3" {
		t.Errorf("checksum: %s", e.Contract())
	}
	if head, err := e.Head(t.Context()); err != nil || head != 16 {
		t.Errorf("head %d, %v", head, err)
	}
	got, err := e.Payments(t.Context(), [32]byte{1}, 1, 16)
	if err != nil || len(got) != 1 || got[0] != (Payment{Amount: 2, TxHash: "0xaa", Block: 7}) {
		t.Errorf("payments %+v, %v", got, err)
	}
	if hash, err := e.PayLocal(t.Context(), [32]byte{1}, 3); err != nil || hash != "0xcc" {
		t.Errorf("pay: %s, %v", hash, err)
	}
	sent := string(seen["eth_sendTransaction"])
	// Selector of pay(bytes32), and 3 gwei in wei.
	for _, want := range []string{`"data":"0x` + Hex(paySelector)[2:] + "01", `"value":"0xb2d05e00"`} {
		if !strings.Contains(sent, want) {
			t.Errorf("transaction %s lacks %s", sent, want)
		}
	}
}

func TestDialRefuses(t *testing.T) {
	wrongChain := rpcServer(t, map[string]any{"eth_chainId": "0x1"}, nil)
	noContract := rpcServer(t, map[string]any{"eth_chainId": "0x7a69", "eth_getCode": "0x"}, nil)
	for name, tc := range map[string]struct{ rail, url, contract string }{
		"unknown rail":  {"mainnet", noContract, testContract},
		"wrong chain":   {RailAnvil, wrongChain, testContract},
		"no contract":   {RailAnvil, noContract, testContract},
		"bad address":   {RailAnvil, noContract, "0x123"},
		"websocket url": {RailAnvil, "wss://node.example/token", testContract},
		"unreachable":   {RailAnvil, "http://127.0.0.1:1/secret-token", testContract},
	} {
		_, err := Dial(t.Context(), tc.rail, tc.url, tc.contract)
		if err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "token") {
			t.Errorf("%s: error leaks the URL: %v", name, err)
		}
	}
}

// Expected values come from `cast sig` and `cast sig-event` on the contract declarations.
func TestContractInterface(t *testing.T) {
	if got := Hex(paySelector); got != "0x8609cad1" {
		t.Errorf("selector %s", got)
	}
	if paymentTopic != "0x3b5907c9aaeaeef015f385111975b015225e1001bf659370e62c15e13373bc6d" {
		t.Errorf("topic %s", paymentTopic)
	}
}
