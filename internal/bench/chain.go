package bench

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"andy-shi88/botp/services"
)

// MainnetNodes are the 10 public RPC endpoints used as the client's nodes.
var MainnetNodes = []string{
	"https://ethereum-rpc.publicnode.com",
	"https://eth.drpc.org",
	"https://eth-pokt.nodies.app",
	"https://eth-mainnet.public.blastapi.io",
	"https://mainnet.gateway.tenderly.co",
	"https://rpc.mevblocker.io",
	"https://eth.rpc.blxrbdn.com",
	"https://rpc.flashbots.net",
	"https://singapore.rpc.blxrbdn.com",
	"https://virginia.rpc.blxrbdn.com",
}

// SepoliaNodes is a smaller default for Sepolia; override with -nodes.
var SepoliaNodes = []string{
	"https://ethereum-sepolia-rpc.publicnode.com",
	"https://sepolia.drpc.org",
	"https://eth-sepolia.public.blastapi.io",
	"https://sepolia.gateway.tenderly.co",
	"https://rpc.sepolia.ethpandaops.io",
}

func DefaultNodes(chain string) []string {
	if chain == "sepolia" {
		return SepoliaNodes
	}
	return MainnetNodes
}

// operators maps a node's registrable domain to the organisation running it,
// so nodes from one operator (e.g. the three blxrbdn.com hosts) are grouped.
var operators = map[string]string{
	"publicnode.com": "Allnodes (PublicNode)",
	"drpc.org":       "dRPC",
	"nodies.app":     "Nodies (POKT)",
	"blastapi.io":    "Blast",
	"tenderly.co":    "Tenderly",
	"mevblocker.io":  "MEV Blocker",
	"blxrbdn.com":    "bloXroute",
	"flashbots.net":  "Flashbots",
	"ethpandaops.io": "ethPandaOps",
}

func Host(node string) string {
	u, err := url.Parse(node)
	if err != nil {
		return node
	}
	return u.Hostname()
}

func Operator(node string) string {
	host := Host(node)
	parts := strings.Split(host, ".")
	if len(parts) >= 2 {
		dom := strings.Join(parts[len(parts)-2:], ".")
		if op, ok := operators[dom]; ok {
			return op
		}
		return dom
	}
	return host
}

// ErrReason classifies a client-side error as http_429, timeout or error.
func ErrReason(err error) (reason string, httpStatus int) {
	if err == nil {
		return "", 0
	}
	var httpErr rpc.HTTPError
	if errors.As(err, &httpErr) {
		httpStatus = httpErr.StatusCode
		if httpErr.StatusCode == 429 {
			return "http_429", 429
		}
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "429") || strings.Contains(msg, "too many request") || strings.Contains(msg, "rate limit"):
		return "http_429", 429
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return "timeout", httpStatus
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout", httpStatus
	}
	return "error", httpStatus
}

// Pool is a set of dialed RPC nodes used round-robin.
type Pool struct {
	URLs    []string
	Clients []*ethclient.Client
	next    atomic.Uint64
}

func DialPool(urls []string) (*Pool, error) {
	p := &Pool{URLs: urls}
	for _, u := range urls {
		c, err := ethclient.Dial(u)
		if err != nil {
			return nil, fmt.Errorf("dial %s: %w", u, err)
		}
		p.Clients = append(p.Clients, c)
	}
	return p, nil
}

// Next returns the index of the next node in round-robin order.
func (p *Pool) Next() int { return int(p.next.Add(1)-1) % len(p.URLs) }

// Generated is the client side of one login: what block the code was made from.
type Generated struct {
	Node     string
	TipBlock uint64 // client's tip when the code was generated (tip_klien)
	Height   uint64 // ℓ = tip − c
	Hash     common.Hash
	Code     string
	GenMs    float64
	Done     time.Time
}

// GenerateCode fetches the client's tip and block tip−c from one node and
// computes the account's code.
func GenerateCode(ctx context.Context, client *ethclient.Client, c uint64, secret string) (Generated, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tip, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return Generated{}, err
	}
	h := tip
	if c > 0 {
		target := new(big.Int).Sub(tip.Number, new(big.Int).SetUint64(c))
		if target.Sign() < 0 {
			target.SetInt64(0)
		}
		if h, err = client.HeaderByNumber(ctx, target); err != nil {
			return Generated{}, err
		}
	}
	g := Generated{
		TipBlock: tip.Number.Uint64(),
		Height:   h.Number.Uint64(),
		Hash:     h.Hash(),
		Code:     services.HashToTOTP(h.Hash(), secret),
	}
	g.Done = time.Now()
	g.GenMs = ms(g.Done.Sub(start))
	return g, nil
}

// GenerateWithFailover tries nodes starting at start until one succeeds and
// returns the result plus the number of failed attempts.
func (p *Pool) GenerateWithFailover(ctx context.Context, start int, c uint64, secret string) (Generated, int, error) {
	failures := 0
	var lastErr error
	for a := 0; a < len(p.URLs); a++ {
		i := (start + a) % len(p.URLs)
		g, err := GenerateCode(ctx, p.Clients[i], c, secret)
		if err == nil {
			g.Node = p.URLs[i]
			return g, failures, nil
		}
		failures++
		lastErr = err
	}
	return Generated{}, failures, fmt.Errorf("all %d nodes failed: %w", len(p.URLs), lastErr)
}

// ---------------------------------------------------------------------------
// Accounts

// Account is a test account; its secret is derived from the master secret the
// same way the server does it.
type Account struct {
	ID     string
	Secret string
}

func NewAccount(master, prefix string) Account {
	id := prefix + "-" + RandHex(8)
	return Account{ID: id, Secret: services.DeriveSecret(master, id)}
}

func (a Account) Code(h common.Hash) string { return services.HashToTOTP(h, a.Secret) }

func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// WrongCode returns a 6-digit code that matches none of the given blocks for
// the account, so the server must check all w candidates.
func WrongCode(a Account, blocks []BlockEntry) string {
	valid := map[string]bool{}
	for _, b := range blocks {
		valid[a.Code(b.Hash)] = true
	}
	for {
		n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
		code := fmt.Sprintf("%06d", n.Int64())
		if !valid[code] {
			return code
		}
	}
}

// ---------------------------------------------------------------------------
// Anvil

// Anvil drives a local anvil node (R1, R2, R3, R7, R8).
type Anvil struct {
	RPC *rpc.Client
	Eth *ethclient.Client
}

func DialAnvil(url string) (*Anvil, error) {
	c, err := rpc.Dial(url)
	if err != nil {
		return nil, err
	}
	return &Anvil{RPC: c, Eth: ethclient.NewClient(c)}, nil
}

func (a *Anvil) Mine(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	return a.RPC.CallContext(ctx, nil, "anvil_mine", fmt.Sprintf("0x%x", n))
}

// SetIntervalMining sets automatic block production every s seconds (0 = off).
func (a *Anvil) SetIntervalMining(ctx context.Context, s int) error {
	return a.RPC.CallContext(ctx, nil, "evm_setIntervalMining", s)
}

func (a *Anvil) Tip(ctx context.Context) (*types.Header, error) {
	return a.Eth.HeaderByNumber(ctx, nil)
}

func (a *Anvil) HashAt(ctx context.Context, height uint64) (common.Hash, error) {
	h, err := a.Eth.HeaderByNumber(ctx, new(big.Int).SetUint64(height))
	if err != nil {
		return common.Hash{}, err
	}
	return h.Hash(), nil
}

// Reorg replaces the last depth blocks. A transaction is included in the first
// new block so the replacement blocks are guaranteed to hash differently; if
// anvil rejects that form, it retries with an empty transaction list.
func (a *Anvil) Reorg(ctx context.Context, depth int) error {
	var accounts []common.Address
	if err := a.RPC.CallContext(ctx, &accounts, "eth_accounts"); err == nil && len(accounts) >= 2 {
		n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
		tx := map[string]any{
			"from":  accounts[0],
			"to":    accounts[1],
			"value": fmt.Sprintf("0x%x", n.Int64()+1),
		}
		if err := a.RPC.CallContext(ctx, nil, "anvil_reorg", depth, [][]any{{tx, 0}}); err == nil {
			return nil
		}
	}
	return a.RPC.CallContext(ctx, nil, "anvil_reorg", depth, []any{})
}

func (a *Anvil) ClientVersion(ctx context.Context) string {
	var v string
	if err := a.RPC.CallContext(ctx, &v, "web3_clientVersion"); err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return v
}

// ClientVersion asks any JSON-RPC endpoint for web3_clientVersion.
func ClientVersion(ctx context.Context, url string) string {
	c, err := rpc.DialContext(ctx, url)
	if err != nil {
		return "unreachable"
	}
	defer c.Close()
	var v string
	if err := c.CallContext(ctx, &v, "web3_clientVersion"); err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return v
}
