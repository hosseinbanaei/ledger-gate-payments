package chain

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/sha3"
)

// The contract interface is one function and one event, so no ABI machinery is needed.
var (
	paySelector  = keccak("pay(bytes32)")[:4]
	paymentTopic = Hex(keccak("PaymentReceived(bytes32,address,uint256)"))
)

var gwei = big.NewInt(1_000_000_000)

const maxResponse = 8 << 20

// EVM is a JSON-RPC client for one LedgerGatePay deployment.
type EVM struct {
	client   *http.Client
	url      string
	contract string
}

// Dial connects to an EVM rail and refuses any endpoint that is not on that rail's chain.
func Dial(ctx context.Context, rail, rpcURL, contract string) (*EVM, error) {
	want, ok := allowedChainIDs[rail]
	if !ok {
		return nil, fmt.Errorf("chain: unsupported rail %q", rail)
	}
	address, err := checksumAddress(contract)
	if err != nil {
		return nil, err
	}
	// The parse error is dropped: it repeats the URL and its API token.
	if u, err := url.Parse(rpcURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("chain: %s RPC URL must be http or https", rail)
	}
	e := &EVM{client: &http.Client{Timeout: 15 * time.Second}, url: rpcURL, contract: address}
	id, err := e.quantity(ctx, "eth_chainId")
	if err != nil {
		return nil, fmt.Errorf("chain: cannot read %s chain id: %w", rail, err)
	}
	if id != uint64(want) {
		return nil, fmt.Errorf("chain: %s RPC reports chain id %d, want %d", rail, id, want)
	}
	var code string
	if err := e.call(ctx, &code, "eth_getCode", address, "latest"); err != nil || len(code) <= len("0x") {
		return nil, fmt.Errorf("chain: no contract at %s on %s", address, rail)
	}
	return e, nil
}

// call performs one JSON-RPC request. Errors never contain the URL, which may carry a token.
func (e *EVM) call(ctx context.Context, result any, method string, params ...any) error {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("chain: %s: invalid request", method)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("chain: %s: %w", method, err)
	}
	defer resp.Body.Close()
	var reply struct {
		Result json.RawMessage
		Error  *struct {
			Code    int
			Message string
		}
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&reply)
	switch {
	case reply.Error != nil:
		return fmt.Errorf("chain: %s: rpc error %d: %s", method, reply.Error.Code, reply.Error.Message)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("chain: %s: http status %d", method, resp.StatusCode)
	case decodeErr != nil || len(reply.Result) == 0 || string(reply.Result) == "null":
		return fmt.Errorf("chain: %s: malformed response", method)
	}
	if err := json.Unmarshal(reply.Result, result); err != nil {
		return fmt.Errorf("chain: %s: unexpected result: %w", method, err)
	}
	return nil
}

func (e *EVM) quantity(ctx context.Context, method string) (uint64, error) {
	var s string
	if err := e.call(ctx, &s, method); err != nil {
		return 0, err
	}
	return parseQuantity(s)
}

func parseQuantity(s string) (uint64, error) {
	digits, ok := strings.CutPrefix(s, "0x")
	n, err := strconv.ParseUint(digits, 16, 64)
	if !ok || err != nil {
		return 0, fmt.Errorf("chain: invalid quantity %q", s)
	}
	return n, nil
}

func (e *EVM) Head(ctx context.Context) (uint64, error) { return e.quantity(ctx, "eth_blockNumber") }

func (e *EVM) Contract() string { return e.contract }

type rpcLog struct {
	Data            string
	BlockNumber     string
	TransactionHash string
	Removed         bool
}

func (e *EVM) Payments(ctx context.Context, reference [32]byte, from, to uint64) ([]Payment, error) {
	if from > to {
		return nil, nil
	}
	var logs []rpcLog
	if err := e.call(ctx, &logs, "eth_getLogs", map[string]any{
		"fromBlock": fmt.Sprintf("0x%x", from),
		"toBlock":   fmt.Sprintf("0x%x", to),
		"address":   e.contract,
		"topics":    []string{paymentTopic, Hex(reference[:])},
	}); err != nil {
		return nil, err
	}
	return decode(logs)
}

func decode(logs []rpcLog) ([]Payment, error) {
	var out []Payment
	for _, l := range logs {
		if l.Removed {
			continue
		}
		data, err := hex.DecodeString(strings.TrimPrefix(l.Data, "0x"))
		if err != nil || len(data) != 32 {
			return nil, fmt.Errorf("chain: malformed event in %s", l.TransactionHash)
		}
		// Fractions of a gwei are not credited.
		amount := new(big.Int).Quo(new(big.Int).SetBytes(data), gwei)
		if !amount.IsInt64() || amount.Int64() > math.MaxInt32*int64(1_000_000_000) {
			return nil, fmt.Errorf("chain: implausible amount in %s", l.TransactionHash)
		}
		block, err := parseQuantity(l.BlockNumber)
		if err != nil {
			return nil, err
		}
		out = append(out, Payment{Amount: amount.Int64(), TxHash: l.TransactionHash, Block: block})
	}
	return out, nil
}

// PayLocal sends a payment from an unlocked account of a local Anvil node. No key is involved.
func (e *EVM) PayLocal(ctx context.Context, reference [32]byte, amount int64) (string, error) {
	var accounts []string
	if err := e.call(ctx, &accounts, "eth_accounts"); err != nil || len(accounts) == 0 {
		return "", errors.New("chain: node has no unlocked account")
	}
	wei := new(big.Int).Mul(big.NewInt(amount), gwei)
	var hash string
	err := e.call(ctx, &hash, "eth_sendTransaction", map[string]any{
		"from":  accounts[0],
		"to":    e.contract,
		"value": "0x" + wei.Text(16),
		"data":  Hex(append(bytes.Clone(paySelector), reference[:]...)),
	})
	return hash, err
}

func keccak(s string) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write([]byte(s))
	return h.Sum(nil)
}

// checksumAddress validates an address and returns its EIP-55 mixed-case form.
func checksumAddress(s string) (string, error) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if _, err := hex.DecodeString(s); err != nil || len(s) != 40 {
		return "", errors.New("chain: invalid contract address")
	}
	out := []byte(strings.ToLower(s))
	hash := hex.EncodeToString(keccak(string(out)))
	for i, c := range out {
		if c >= 'a' && hash[i] >= '8' {
			out[i] = c - 'a' + 'A'
		}
	}
	return "0x" + string(out), nil
}
