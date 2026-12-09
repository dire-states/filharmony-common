package lotus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-bitfield"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/big"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/crypto"
	"github.com/filecoin-project/go-state-types/dline"
	"github.com/filecoin-project/go-state-types/network"
	"github.com/ipfs/go-cid"
)

// maxResponseSize bounds how much of a node response is read. MpoolSelect and
// StateMinerSectors can be large.
var maxResponseSize = 64 << 20

// defaultCallTimeout applies to calls whose context has no deadline. Long
// calls such as StateWaitMsg set their own.
const defaultCallTimeout = 2 * time.Minute

// Client is a minimal JSON-RPC 2.0 client for the Lotus full node API,
// covering only the methods the miner uses. It deliberately avoids
// lotus/api/client and its dependency tree (and cgo).
type Client struct {
	url   string
	token string
	http  *http.Client
}

func NewClient(url, token string) *Client {
	return &Client{url: url, token: token, http: &http.Client{}}
}

// RPCError is an error the node returned. It means the node received the
// request and refused it, unlike transport errors, after which the outcome is
// unknown.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("lotus: %s (code %d)", e.Message, e.Code)
}

// call invokes Filecoin.<method> and decodes the result into result.
func (c *Client) call(ctx context.Context, method string, result any, params ...any) error {
	if params == nil {
		params = []any{}
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultCallTimeout)
		defer cancel()
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "Filecoin." + method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("lotus %s: %w", method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponseSize)+1))
	if err != nil {
		return fmt.Errorf("lotus %s: reading response: %w", method, err)
	}
	if len(data) > maxResponseSize {
		return fmt.Errorf("lotus %s: the response is larger than %d MiB", method, maxResponseSize>>20)
	}

	var out struct {
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(data, &out); err != nil || (out.Error == nil && out.Result == nil) {
		// 4xx is refused before the method runs (e.g. a bad token); anything
		// else without a JSON-RPC body leaves the outcome unknown.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			msg := "HTTP " + resp.Status
			if body := bytes.TrimSpace(data); len(body) > 0 {
				msg += ": " + string(body)
			}
			if resp.StatusCode == http.StatusUnauthorized {
				msg += " (check the API token)"
			}
			return &RPCError{Code: resp.StatusCode, Message: msg}
		}
		return fmt.Errorf("lotus %s: unexpected response (HTTP %s)", method, resp.Status)
	}
	if out.Error != nil {
		return fmt.Errorf("lotus %s: %w", method, out.Error)
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(out.Result, result); err != nil {
		return fmt.Errorf("lotus %s: decoding result: %w", method, err)
	}
	return nil
}

// TSK is the JSON form of a types.TipSetKey. nil means the chain head.
type TSK []cid.Cid

// Head selects the node's current head in calls that take a tipset key.
var Head TSK

// Version is the node's build, as Filecoin.Version reports it.
type Version struct {
	Version    string
	APIVersion uint32
	BlockDelay uint64
}

func (c *Client) Version(ctx context.Context) (*Version, error) {
	var v Version
	err := c.call(ctx, "Version", &v)
	return &v, err
}

func (c *Client) StateNetworkName(ctx context.Context) (string, error) {
	var name string
	err := c.call(ctx, "StateNetworkName", &name)
	return name, err
}

func (c *Client) StateNetworkVersion(ctx context.Context, ts TSK) (network.Version, error) {
	var v network.Version
	err := c.call(ctx, "StateNetworkVersion", &v, ts)
	return v, err
}

func (c *Client) ChainHead(ctx context.Context) (*TipSet, error) {
	var ts TipSet
	err := c.call(ctx, "ChainHead", &ts)
	return &ts, err
}

func (c *Client) ChainGetTipSetByHeight(ctx context.Context, h abi.ChainEpoch, ts TSK) (*TipSet, error) {
	var out TipSet
	err := c.call(ctx, "ChainGetTipSetByHeight", &out, h, ts)
	return &out, err
}

func (c *Client) WalletHas(ctx context.Context, addr address.Address) (bool, error) {
	var has bool
	err := c.call(ctx, "WalletHas", &has, addr)
	return has, err
}

func (c *Client) WalletBalance(ctx context.Context, addr address.Address) (big.Int, error) {
	var b big.Int
	err := c.call(ctx, "WalletBalance", &b, addr)
	return b, err
}

// WalletSign signs data with the key for addr in the node's wallet.
func (c *Client) WalletSign(ctx context.Context, addr address.Address, data []byte) (*crypto.Signature, error) {
	var sig crypto.Signature
	err := c.call(ctx, "WalletSign", &sig, addr, data)
	return &sig, err
}

func (c *Client) StateAccountKey(ctx context.Context, addr address.Address) (address.Address, error) {
	var key address.Address
	err := c.call(ctx, "StateAccountKey", &key, addr, Head)
	return key, err
}

func (c *Client) StateLookupID(ctx context.Context, addr address.Address) (address.Address, error) {
	var id address.Address
	err := c.call(ctx, "StateLookupID", &id, addr, Head)
	return id, err
}

// MpoolPushMessage has the node assign the nonce, estimate gas, sign with its
// wallet and push msg to the message pool.
func (c *Client) MpoolPushMessage(ctx context.Context, msg Message, spec SendSpec) (SignedMessage, error) {
	var sm SignedMessage
	err := c.call(ctx, "MpoolPushMessage", &sm, msg, spec)
	return sm, err
}

// MpoolPending returns the messages waiting in the node's message pool.
func (c *Client) MpoolPending(ctx context.Context) ([]SignedMessage, error) {
	var out []SignedMessage
	err := c.call(ctx, "MpoolPending", &out, Head)
	return out, err
}

// ChainGetMessage returns the message with id from the node's store, which
// has it from the moment it is pushed.
func (c *Client) ChainGetMessage(ctx context.Context, id cid.Cid) (*Message, error) {
	var m *Message
	err := c.call(ctx, "ChainGetMessage", &m, id)
	return m, err
}

// ChainGetMessagesInTipset returns the messages in the blocks of ts, which
// are executed, and get their receipts, with the next tipset.
func (c *Client) ChainGetMessagesInTipset(ctx context.Context, ts TSK) ([]TipSetMessage, error) {
	var out []TipSetMessage
	err := c.call(ctx, "ChainGetMessagesInTipset", &out, ts)
	return out, err
}

// StateWaitMsg blocks until the message with id has been on chain for
// confidence epochs, following replacements. It searches the whole chain
// (limit -1), so ctx should carry a deadline.
func (c *Client) StateWaitMsg(ctx context.Context, id cid.Cid, confidence int64) (*MsgLookup, error) {
	var l MsgLookup
	err := c.call(ctx, "StateWaitMsg", &l, id, confidence, -1, true)
	return &l, err
}

// StateSearchMsg looks for a message on chain without waiting. It returns
// nil if the message hasn't landed.
func (c *Client) StateSearchMsg(ctx context.Context, id cid.Cid) (*MsgLookup, error) {
	var l *MsgLookup
	err := c.call(ctx, "StateSearchMsg", &l, Head, id, -1, true)
	return l, err
}

func (c *Client) StateMinerInfo(ctx context.Context, maddr address.Address) (*MinerInfo, error) {
	var mi MinerInfo
	err := c.call(ctx, "StateMinerInfo", &mi, maddr, Head)
	return &mi, err
}

func (c *Client) StateMinerPower(ctx context.Context, maddr address.Address) (*MinerPower, error) {
	var p MinerPower
	err := c.call(ctx, "StateMinerPower", &p, maddr, Head)
	return &p, err
}

func (c *Client) StateMinerAvailableBalance(ctx context.Context, maddr address.Address) (big.Int, error) {
	var b big.Int
	err := c.call(ctx, "StateMinerAvailableBalance", &b, maddr, Head)
	return b, err
}

func (c *Client) StateMinerProvingDeadline(ctx context.Context, maddr address.Address, ts TSK) (*dline.Info, error) {
	var di dline.Info
	err := c.call(ctx, "StateMinerProvingDeadline", &di, maddr, ts)
	return &di, err
}

func (c *Client) StateMinerDeadlines(ctx context.Context, maddr address.Address, ts TSK) ([]Deadline, error) {
	var ds []Deadline
	err := c.call(ctx, "StateMinerDeadlines", &ds, maddr, ts)
	return ds, err
}

func (c *Client) StateMinerPartitions(ctx context.Context, maddr address.Address, dl uint64, ts TSK) ([]Partition, error) {
	var ps []Partition
	err := c.call(ctx, "StateMinerPartitions", &ps, maddr, dl, ts)
	return ps, err
}

// StateMinerSectors returns the on-chain info of the sectors in filter, or of
// all sectors if filter is nil.
func (c *Client) StateMinerSectors(ctx context.Context, maddr address.Address, filter *bitfield.BitField, ts TSK) ([]*miner.SectorOnChainInfo, error) {
	var out []*miner.SectorOnChainInfo
	err := c.call(ctx, "StateMinerSectors", &out, maddr, filter, ts)
	return out, err
}

func (c *Client) StateMinerFaults(ctx context.Context, maddr address.Address) (bitfield.BitField, error) {
	var bf bitfield.BitField
	err := c.call(ctx, "StateMinerFaults", &bf, maddr, Head)
	return bf, err
}

func (c *Client) StateMinerSectorAllocated(ctx context.Context, maddr address.Address, n abi.SectorNumber) (bool, error) {
	var b bool
	err := c.call(ctx, "StateMinerSectorAllocated", &b, maddr, n, Head)
	return b, err
}

// StateSectorPreCommitInfo returns nil if the sector isn't pre-committed.
func (c *Client) StateSectorPreCommitInfo(ctx context.Context, maddr address.Address, n abi.SectorNumber) (*miner.SectorPreCommitOnChainInfo, error) {
	var out *miner.SectorPreCommitOnChainInfo
	err := c.call(ctx, "StateSectorPreCommitInfo", &out, maddr, n, Head)
	return out, err
}

// StateSectorGetInfo returns nil if the sector isn't on chain.
func (c *Client) StateSectorGetInfo(ctx context.Context, maddr address.Address, n abi.SectorNumber) (*miner.SectorOnChainInfo, error) {
	var out *miner.SectorOnChainInfo
	err := c.call(ctx, "StateSectorGetInfo", &out, maddr, n, Head)
	return out, err
}

// StateSectorPartition returns where the miner's deadlines keep sector n.
func (c *Client) StateSectorPartition(ctx context.Context, maddr address.Address, n abi.SectorNumber) (*SectorLocation, error) {
	var out *SectorLocation
	err := c.call(ctx, "StateSectorPartition", &out, maddr, n, Head)
	if err == nil && out == nil {
		err = fmt.Errorf("sector %d is in no deadline", n)
	}
	return out, err
}

func (c *Client) StateMinerCreationDeposit(ctx context.Context) (big.Int, error) {
	var b big.Int
	err := c.call(ctx, "StateMinerCreationDeposit", &b, Head)
	return b, err
}

func (c *Client) StateMinerPreCommitDepositForPower(ctx context.Context, maddr address.Address, pci miner.SectorPreCommitInfo) (big.Int, error) {
	var b big.Int
	err := c.call(ctx, "StateMinerPreCommitDepositForPower", &b, maddr, pci, Head)
	return b, err
}

func (c *Client) StateMinerInitialPledgeForSector(ctx context.Context, duration abi.ChainEpoch, size abi.SectorSize, verifiedSize uint64) (big.Int, error) {
	var b big.Int
	err := c.call(ctx, "StateMinerInitialPledgeForSector", &b, duration, size, verifiedSize, Head)
	return b, err
}

func (c *Client) StateGetRandomnessFromTickets(ctx context.Context, dst crypto.DomainSeparationTag, epoch abi.ChainEpoch, entropy []byte, ts TSK) (abi.Randomness, error) {
	var r abi.Randomness
	err := c.call(ctx, "StateGetRandomnessFromTickets", &r, dst, epoch, entropy, ts)
	return r, err
}

func (c *Client) StateGetRandomnessFromBeacon(ctx context.Context, dst crypto.DomainSeparationTag, epoch abi.ChainEpoch, entropy []byte, ts TSK) (abi.Randomness, error) {
	var r abi.Randomness
	err := c.call(ctx, "StateGetRandomnessFromBeacon", &r, dst, epoch, entropy, ts)
	return r, err
}

func (c *Client) MinerGetBaseInfo(ctx context.Context, maddr address.Address, round abi.ChainEpoch, ts TSK) (*MiningBaseInfo, error) {
	var bi *MiningBaseInfo
	err := c.call(ctx, "MinerGetBaseInfo", &bi, maddr, round, ts)
	return bi, err
}

// MpoolSelect returns the messages to include in a block on ts, as raw JSON
// SignedMessages passed straight back into MinerCreateBlock.
func (c *Client) MpoolSelect(ctx context.Context, ts TSK, ticketQuality float64) ([]json.RawMessage, error) {
	var msgs []json.RawMessage
	err := c.call(ctx, "MpoolSelect", &msgs, ts, ticketQuality)
	return msgs, err
}

// MinerCreateBlock has the node assemble and sign a block. The result is the
// raw BlockMsg, passed straight to SyncSubmitBlock.
func (c *Client) MinerCreateBlock(ctx context.Context, bt *BlockTemplate) (json.RawMessage, error) {
	var blk json.RawMessage
	err := c.call(ctx, "MinerCreateBlock", &blk, bt)
	return blk, err
}

func (c *Client) SyncSubmitBlock(ctx context.Context, blk json.RawMessage) error {
	return c.call(ctx, "SyncSubmitBlock", nil, blk)
}

type NetworkParams struct {
	NetworkName             string
	BlockDelaySecs          uint64
	PreCommitChallengeDelay abi.ChainEpoch
	GenesisTimestamp        uint64
}

func (c *Client) StateGetNetworkParams(ctx context.Context) (*NetworkParams, error) {
	var p NetworkParams
	err := c.call(ctx, "StateGetNetworkParams", &p)
	return &p, err
}

// SyncStage is the stage of one of the node's sync workers (api.SyncStateStage).
type SyncStage int

const (
	SyncIdle SyncStage = iota
	SyncHeaders
	SyncPersistHeaders
	SyncMessages
	SyncComplete
	SyncErrored
	SyncFetchingMessages
)

// ActiveSync is the state of one sync worker. Base and Target are nil while
// the worker has never run.
type ActiveSync struct {
	WorkerID uint64
	Base     *TipSet
	Target   *TipSet
	Stage    SyncStage
	Height   abi.ChainEpoch
	Message  string
}

type SyncState struct {
	ActiveSyncs []ActiveSync
}

// SyncState returns the node's sync workers. A node whose blocks all come
// from its own miner has none.
func (c *Client) SyncState(ctx context.Context) (*SyncState, error) {
	var s SyncState
	err := c.call(ctx, "SyncState", &s)
	return &s, err
}
