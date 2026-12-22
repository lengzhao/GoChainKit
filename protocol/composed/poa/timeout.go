package poa

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
)

// Byte encodings frozen by S1 for the S0 consensus rules (docs/sharding/
// consensus.md §2–§3). S2 wires them into proposal, fill and voting.

// TimeoutDomain is the signing domain of timeout votes on chain (the shard's
// genesis binding), so votes of other shards or platforms never verify.
func TimeoutDomain(chain core.ID) signcap.Domain {
	return signcap.Domain{Chain: chain, Purpose: "shard/timeout", Version: "1"}
}

// TimeoutPayload = "gck-shard-timeout\0" ‖ BE64(height) ‖ BE64(view). It
// names neither parent nor reason, so honest votes aggregate (CV-01).
func TimeoutPayload(height, view uint64) []byte {
	out := []byte("gck-shard-timeout\x00")
	out = binary.BigEndian.AppendUint64(out, height)
	return binary.BigEndian.AppendUint64(out, view)
}

// TimeoutCertificate is a quorum of timeout votes for (Height, View).
// Signers is a bitmap over the parent-anchored member set, lowest index in
// the most significant bit of byte 0; Signatures follow the set bits in order.
type TimeoutCertificate struct {
	Height, View uint64
	Signers      []byte
	Signatures   [][]byte
}

// MaxCertificateMembers bounds the bitmap of a certificate.
const MaxCertificateMembers = 1024

// Indices returns the signer positions in ascending order.
func (c TimeoutCertificate) Indices() []int {
	var out []int
	for i, b := range c.Signers {
		for j := 7; j >= 0; j-- {
			if b&(1<<j) != 0 {
				out = append(out, i*8+7-j)
			}
		}
	}
	return out
}

// Encode = BE64 height ‖ BE64 view ‖ BE16 bitmap bytes ‖ bitmap ‖
// BE16 count ‖ (BE16 len ‖ signature)*.
func (c TimeoutCertificate) Encode() ([]byte, error) {
	if e := c.check(); e != nil {
		return nil, e
	}
	out := binary.BigEndian.AppendUint64(nil, c.Height)
	out = binary.BigEndian.AppendUint64(out, c.View)
	out = binary.BigEndian.AppendUint16(out, uint16(len(c.Signers)))
	out = append(out, c.Signers...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(c.Signatures)))
	for _, s := range c.Signatures {
		out = binary.BigEndian.AppendUint16(out, uint16(len(s)))
		out = append(out, s...)
	}
	return out, nil
}

func (c TimeoutCertificate) check() error {
	if len(c.Signers) == 0 || len(c.Signers) > MaxCertificateMembers/8 || c.Signers[len(c.Signers)-1] == 0 {
		return fmt.Errorf("timeout certificate bitmap must be 1..%d bytes without trailing zero bytes", MaxCertificateMembers/8)
	}
	count := 0
	for _, b := range c.Signers {
		count += bits.OnesCount8(b)
	}
	if count != len(c.Signatures) {
		return fmt.Errorf("timeout certificate has %d signers and %d signatures", count, len(c.Signatures))
	}
	for _, s := range c.Signatures {
		if len(s) == 0 || len(s) > 1<<10 {
			return fmt.Errorf("timeout certificate signature size")
		}
	}
	return nil
}

// DecodeTimeoutCertificate inverts Encode, rejecting any non-canonical form.
func DecodeTimeoutCertificate(data []byte) (TimeoutCertificate, error) {
	var c TimeoutCertificate
	fail := fmt.Errorf("invalid timeout certificate encoding")
	if len(data) < 18 {
		return c, fail
	}
	c.Height = binary.BigEndian.Uint64(data)
	c.View = binary.BigEndian.Uint64(data[8:])
	n := int(binary.BigEndian.Uint16(data[16:]))
	p := data[18:]
	if len(p) < n+2 {
		return c, fail
	}
	c.Signers = bytes.Clone(p[:n])
	count := int(binary.BigEndian.Uint16(p[n:]))
	p = p[n+2:]
	for range count {
		if len(p) < 2 {
			return c, fail
		}
		l := int(binary.BigEndian.Uint16(p))
		if len(p) < 2+l {
			return c, fail
		}
		c.Signatures = append(c.Signatures, bytes.Clone(p[2:2+l]))
		p = p[2+l:]
	}
	if len(p) != 0 {
		return c, fail
	}
	return c, c.check()
}

// ConsensusV1 is the Header.Consensus content of the neighbor protocol:
// (Height, View, MemberSetID), replacing the epoch-based slot encoding. The
// first block signed by a new governed set also announces its members, so
// neighbors following headers only learn the keys (governed.go).
type ConsensusV1 struct {
	Height, View uint64
	MemberSet    [32]byte
	Announce     []valcap.Member
}

// Encode = "gck-poa/v1\0" ‖ BE64 height ‖ BE64 view ‖ member set ID
// [‖ shardcap.AppendMembers(Announce)].
func (c ConsensusV1) Encode() []byte {
	out := []byte("gck-poa/v1\x00")
	out = binary.BigEndian.AppendUint64(out, c.Height)
	out = binary.BigEndian.AppendUint64(out, c.View)
	out = append(out, c.MemberSet[:]...)
	if c.Announce != nil {
		out = shardcap.AppendMembers(out, c.Announce)
	}
	return out
}

// DecodeConsensusV1 inverts Encode.
func DecodeConsensusV1(data []byte) (ConsensusV1, error) {
	const prefix = "gck-poa/v1\x00"
	var c ConsensusV1
	if len(data) < len(prefix)+48 || string(data[:len(prefix)]) != prefix {
		return c, fmt.Errorf("invalid v1 consensus encoding")
	}
	p := data[len(prefix):]
	c.Height = binary.BigEndian.Uint64(p)
	c.View = binary.BigEndian.Uint64(p[8:])
	copy(c.MemberSet[:], p[16:])
	if rest := p[48:]; len(rest) != 0 {
		ms, tail, e := shardcap.ReadMembers(rest)
		if e != nil || len(tail) != 0 || setID(shardcap.SetID(ms)) != c.MemberSet {
			return c, fmt.Errorf("invalid v1 consensus member announcement")
		}
		c.Announce = ms
	}
	return c, nil
}

// Proposer is the member index scheduled for (height, view) among n:
// (height − 1 + view) mod n, computed without overflow; height ≥ 1.
func Proposer(height, view uint64, n int) int {
	h := (height - 1) % uint64(n)
	return int((h + view%uint64(n)) % uint64(n))
}
