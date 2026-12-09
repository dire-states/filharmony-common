// Package post has what Window PoSt and block production share: finding a
// sector's files across the sealers' sector dirs, the fm-wpost/fm-winpost
// request and reply, the head watcher and the persisted on/off switch.
package post

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/proof"
	"github.com/ipfs/go-cid"

	"github.com/dire-states/filharmony-common/lotus"
)

// WindowProof and WinningProof map a seal proof to its PoSt types
// (StackedDrg*V1_1 -> StackedDrgWindow*V1_1 / StackedDrgWinning*V1). The
// result is -1 (invalid) for a seal proof with no PoSt type registered.
func WindowProof(sp abi.RegisteredSealProof) abi.RegisteredPoStProof {
	p, err := sp.RegisteredWindowPoStProof()
	if err == nil {
		p, err = p.ToV1_1PostProof()
	}
	if err != nil {
		return abi.RegisteredPoStProof(-1)
	}
	return p
}

func WinningProof(sp abi.RegisteredSealProof) abi.RegisteredPoStProof {
	p, err := sp.RegisteredWinningPoStProof()
	if err != nil {
		return abi.RegisteredPoStProof(-1)
	}
	return p
}

// SectorReq is one sector in an fm-wpost/fm-winpost/fm-check request.
type SectorReq struct {
	SectorNumber uint64 `json:"sector_number"`
	CommR        string `json:"comm_r"`
	CacheDir     string `json:"cache_dir"`
	SealedPath   string `json:"sealed_path"`
}

// Sectors finds sector files in a list of sector dirs: every sealer's
// sectors directory as mounted on this host, each holding <n>/sealed and
// <n>/cache, and for a sector upgraded with data (Snap Deals) <n>/update and
// <n>/update-cache.
type Sectors struct {
	Dirs []string
}

// Req builds the request entry for an on-chain sector with the given sealed
// CID. upgraded says whether the chain has a sector key for it, that is,
// whether a replica update landed: from that epoch on the sealed CID is the
// update replica's and that is the file to prove. Deciding from chain state
// switches every prover at the right epoch without the sealer telling them.
// A sector found in no dir points at the first one, so the task reports it
// faulty (and it is skipped) instead of the whole proof failing.
func (s Sectors) Req(n abi.SectorNumber, sealedCID cid.Cid, upgraded bool) (SectorReq, error) {
	commR, err := commcid.CIDToReplicaCommitmentV1(sealedCID)
	if err != nil {
		return SectorReq{}, err
	}
	replica, cache := "sealed", "cache"
	if upgraded {
		replica, cache = "update", "update-cache"
	}
	// The dir with the replica to prove comes first: a stale copy elsewhere
	// (one with only the sector key, say) must not shadow it.
	dir := s.locate(n, replica)
	if dir == "" {
		dir = s.Locate(n)
	}
	return SectorReq{SectorNumber: uint64(n), CommR: hex.EncodeToString(commR), CacheDir: filepath.Join(dir, cache), SealedPath: filepath.Join(dir, replica)}, nil
}

// Locate returns the directory of sector n: the first dir holding a replica
// of it, or where the first dir would hold it.
func (s Sectors) Locate(n abi.SectorNumber) string {
	if p := s.locate(n, "sealed", "update"); p != "" {
		return p
	}
	if len(s.Dirs) == 0 {
		return ""
	}
	return filepath.Join(s.Dirs[0], fmt.Sprint(n))
}

// locate returns the first dir of sector n holding one of files, or "".
func (s Sectors) locate(n abi.SectorNumber, files ...string) string {
	for _, d := range s.Dirs {
		p := filepath.Join(d, fmt.Sprint(n))
		for _, f := range files {
			if _, err := os.Stat(filepath.Join(p, f)); err == nil {
				return p
			}
		}
	}
	return ""
}

// DecodeProofs reads the proofs from an fm-wpost/fm-winpost result.
func DecodeProofs(raw json.RawMessage) ([]proof.PoStProof, error) {
	var r struct {
		Proofs []struct {
			PostProof abi.RegisteredPoStProof `json:"post_proof"`
			Proof     string                  `json:"proof"`
		} `json:"proofs"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	out := make([]proof.PoStProof, len(r.Proofs))
	for i, p := range r.Proofs {
		b, err := base64.StdEncoding.DecodeString(p.Proof)
		if err != nil {
			return nil, err
		}
		out[i] = proof.PoStProof{PoStProof: p.PostProof, ProofBytes: b}
	}
	if len(out) == 0 {
		return nil, errors.New("no proofs returned")
	}
	return out, nil
}

// Switch is the persisted on/off state of a duty.
type Switch struct {
	Enabled      bool       `json:"enabled"`
	PausedReason string     `json:"paused_reason,omitempty"`
	ChangedAt    *time.Time `json:"changed_at,omitempty"`
}

// Set turns the switch on, or off with reason.
func (s *Switch) Set(on bool, reason string) {
	now := time.Now().UTC()
	s.Enabled, s.ChangedAt, s.PausedReason = on, &now, ""
	if !on {
		s.PausedReason = reason
	}
}

// HeadPollInterval is how often the watcher asks the node for its head.
var HeadPollInterval = 2 * time.Second

// HeadTimeout bounds one head request. A node that hangs must cost the
// watcher seconds, not the client's default of minutes: block production
// runs off these polls.
var HeadTimeout = 10 * time.Second

// Watch polls the node's head until ctx ends. It calls onHead for every new
// head and onTick on every poll once a head was seen (block production mines
// null rounds on the same base).
func Watch(ctx context.Context, node *lotus.Client, onHead, onTick func(*lotus.TipSet)) {
	t := time.NewTicker(HeadPollInterval)
	defer t.Stop()
	var last *lotus.TipSet
	for {
		hctx, cancel := context.WithTimeout(ctx, HeadTimeout)
		ts, err := node.ChainHead(hctx)
		cancel()
		if err == nil && (last == nil || ts.Height != last.Height || !slices.Equal(ts.Cids, last.Cids)) {
			last = ts
			if onHead != nil {
				onHead(ts)
			}
		} else if err != nil && ctx.Err() == nil {
			log.Printf("head watcher: %v", err)
		}
		if last != nil && onTick != nil {
			onTick(last)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
