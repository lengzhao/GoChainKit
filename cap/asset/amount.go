package asset

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"strings"

	"github.com/holiman/uint256"
)

// Asset amounts (docs/sharding/asset-amount.md): an unsigned 128-bit integer
// count of the native currency's smallest unit; one coin is 10^18 units.
// Arithmetic is exact and checked: overflow, underflow and division by zero
// return errors, never wrap or saturate. No value passes through a float.

// Decimals is the number of decimal places of one coin.
const Decimals = 18

// AmountSize is the fixed binary width of an amount.
const AmountSize = 16

var (
	ErrAmountOverflow  = errors.New("asset amount overflow")
	ErrAmountUnderflow = errors.New("asset amount underflow")
	ErrDivisionByZero  = errors.New("asset amount division by zero")
	ErrAmountSyntax    = errors.New("invalid asset amount")
)

// Amount is a non-negative count of smallest currency units, at most
// MaxAmount. The zero value is zero.
type Amount struct{ hi, lo uint64 }

// MaxAmount is 2^128 - 1.
var MaxAmount = Amount{^uint64(0), ^uint64(0)}

// Coin is 10^18 smallest units.
var Coin = Units(1_000_000_000_000_000_000)

// Units returns v smallest units.
func Units(v uint64) Amount { return Amount{lo: v} }

// AmountFromParts returns hi·2^64 + lo.
func AmountFromParts(hi, lo uint64) Amount { return Amount{hi, lo} }

// Parts returns the high and low 64-bit halves.
func (a Amount) Parts() (hi, lo uint64) { return a.hi, a.lo }

func (a Amount) IsZero() bool { return a.hi == 0 && a.lo == 0 }

// Uint64 returns a as uint64 and whether it fits.
func (a Amount) Uint64() (uint64, bool) { return a.lo, a.hi == 0 }

// Cmp returns -1, 0 or 1.
func (a Amount) Cmp(b Amount) int {
	switch {
	case a.hi < b.hi || a.hi == b.hi && a.lo < b.lo:
		return -1
	case a == b:
		return 0
	}
	return 1
}
func (a Amount) Less(b Amount) bool { return a.Cmp(b) < 0 }

// Add returns a+b or ErrAmountOverflow.
func (a Amount) Add(b Amount) (Amount, error) {
	lo, c := bits.Add64(a.lo, b.lo, 0)
	hi, c := bits.Add64(a.hi, b.hi, c)
	if c != 0 {
		return Amount{}, ErrAmountOverflow
	}
	return Amount{hi, lo}, nil
}

// Sub returns a-b or ErrAmountUnderflow.
func (a Amount) Sub(b Amount) (Amount, error) {
	lo, c := bits.Sub64(a.lo, b.lo, 0)
	hi, c := bits.Sub64(a.hi, b.hi, c)
	if c != 0 {
		return Amount{}, ErrAmountUnderflow
	}
	return Amount{hi, lo}, nil
}

// Mul returns a·b or ErrAmountOverflow.
func (a Amount) Mul(b Amount) (Amount, error) {
	p := a.u256()
	if _, overflow := p.MulOverflow(p, b.u256()); overflow {
		return Amount{}, ErrAmountOverflow
	}
	return fromU256(p)
}

// MulUint64 returns a·n, e.g. gas × price.
func (a Amount) MulUint64(n uint64) (Amount, error) { return a.Mul(Units(n)) }

// MulDiv returns floor(a·b/d) with the full 256-bit product; only the
// quotient must fit: MulDiv(Max, Max, Max) = Max.
func MulDiv(a, b, d Amount) (Amount, error) {
	if d.IsZero() {
		return Amount{}, ErrDivisionByZero
	}
	var q uint256.Int
	if _, overflow := q.MulDivOverflow(a.u256(), b.u256(), d.u256()); overflow {
		return Amount{}, ErrAmountOverflow
	}
	return fromU256(&q)
}

// Div returns floor(a/d).
func (a Amount) Div(d Amount) (Amount, error) { return MulDiv(a, Units(1), d) }

func (a Amount) u256() *uint256.Int { return &uint256.Int{a.lo, a.hi, 0, 0} }
func fromU256(v *uint256.Int) (Amount, error) {
	if v[2] != 0 || v[3] != 0 {
		return Amount{}, ErrAmountOverflow
	}
	return Amount{v[1], v[0]}, nil
}

// Sum adds amounts, failing on overflow.
func Sum(v ...Amount) (Amount, error) {
	var t Amount
	var err error
	for _, x := range v {
		if t, err = t.Add(x); err != nil {
			return Amount{}, err
		}
	}
	return t, nil
}

// Bytes is the canonical binary encoding: 16 bytes, unsigned big-endian.
func (a Amount) Bytes() []byte { return a.Append(nil) }

// Append appends the 16-byte encoding.
func (a Amount) Append(b []byte) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(b, a.hi), a.lo)
}

// AmountFromBytes decodes exactly 16 bytes.
func AmountFromBytes(b []byte) (Amount, error) {
	if len(b) != AmountSize {
		return Amount{}, fmt.Errorf("%w: encoding is %d bytes, want %d", ErrAmountSyntax, len(b), AmountSize)
	}
	return Amount{binary.BigEndian.Uint64(b), binary.BigEndian.Uint64(b[8:])}, nil
}

// String is the decimal count of smallest units.
func (a Amount) String() string { return a.u256().Dec() }

// ParseAmount parses a canonical decimal count of smallest units: digits
// only, no leading zero except "0" itself, at most MaxAmount.
func ParseAmount(s string) (Amount, error) {
	if s == "" || len(s) > 39 || len(s) > 1 && s[0] == '0' {
		return Amount{}, fmt.Errorf("%w: %q", ErrAmountSyntax, s)
	}
	var v uint256.Int
	ten := uint256.NewInt(10)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return Amount{}, fmt.Errorf("%w: %q", ErrAmountSyntax, s)
		}
		v.Mul(&v, ten)
		v.AddUint64(&v, uint64(c-'0'))
	}
	a, err := fromU256(&v)
	if err != nil {
		return Amount{}, fmt.Errorf("%w: %q exceeds 2^128-1", ErrAmountOverflow, s)
	}
	return a, nil
}

// MarshalText (and thus JSON) is the quoted decimal string of units.
func (a Amount) MarshalText() ([]byte, error) { return []byte(a.String()), nil }
func (a *Amount) UnmarshalText(b []byte) error {
	v, err := ParseAmount(string(b))
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// UnmarshalJSON accepts only a JSON string, so a bare number, which some
// decoders would round through a float, is refused.
func (a *Amount) UnmarshalJSON(b []byte) error {
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		return fmt.Errorf("%w: amounts are quoted decimal strings, got %s", ErrAmountSyntax, b)
	}
	return a.UnmarshalText(b[1 : len(b)-1])
}

// ParseCoins parses a human amount in coins, such as "1.25": an integer part
// and at most Decimals fraction digits, right-padded with zeros. Signs,
// exponents, spaces and separators are refused.
func ParseCoins(s string) (Amount, error) {
	whole, frac, dot := strings.Cut(s, ".")
	if whole == "" || dot && frac == "" || len(frac) > Decimals {
		return Amount{}, fmt.Errorf("%w: %q (at most %d decimals)", ErrAmountSyntax, s, Decimals)
	}
	whole = strings.TrimLeft(whole, "0")
	digits := whole + frac + strings.Repeat("0", Decimals-len(frac))
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		digits = "0"
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && c != '.' {
			return Amount{}, fmt.Errorf("%w: %q", ErrAmountSyntax, s)
		}
	}
	return ParseAmount(digits)
}

// Coins formats a in coins without trailing fraction zeros: 1250000000000000000
// is "1.25" and 1 is "0.000000000000000001".
func (a Amount) Coins() string {
	s := a.String()
	if len(s) <= Decimals {
		s = strings.Repeat("0", Decimals-len(s)+1) + s
	}
	whole, frac := s[:len(s)-Decimals], strings.TrimRight(s[len(s)-Decimals:], "0")
	if frac == "" {
		return whole
	}
	return whole + "." + frac
}

// Shares counts a vault's share units (validator-election.md). Shares use the
// same width and checked arithmetic as amounts but are a distinct type:
// shares of different vaults and amounts of currency never mix implicitly.
type Shares struct{ v Amount }

// InitialShareRate is the share units issued per currency unit on the first
// deposit into an empty vault (1:10,000).
const InitialShareRate = 10_000

func SharesOf(v Amount) Shares                { return Shares{v} }
func (s Shares) Units() Amount                { return s.v }
func (s Shares) IsZero() bool                 { return s.v.IsZero() }
func (s Shares) Cmp(o Shares) int             { return s.v.Cmp(o.v) }
func (s Shares) String() string               { return s.v.String() }
func (s Shares) Bytes() []byte                { return s.v.Bytes() }
func (s Shares) MarshalText() ([]byte, error) { return s.v.MarshalText() }
func (s *Shares) UnmarshalText(b []byte) error {
	return s.v.UnmarshalText(b)
}
func (s *Shares) UnmarshalJSON(b []byte) error { return s.v.UnmarshalJSON(b) }
func (s Shares) Add(o Shares) (Shares, error) {
	v, err := s.v.Add(o.v)
	return Shares{v}, err
}
func (s Shares) Sub(o Shares) (Shares, error) {
	v, err := s.v.Sub(o.v)
	return Shares{v}, err
}

// Issue returns the shares minted for deposit into a vault holding balance
// with total shares outstanding, rounding down: deposit × 10,000 into an
// empty vault, else floor(deposit × total / balance). It fails when the new
// total would exceed MaxAmount, or when the result is zero.
func Issue(deposit, balance Amount, total Shares) (Shares, error) {
	var (
		n   Amount
		err error
	)
	if total.IsZero() {
		if !balance.IsZero() {
			return Shares{}, fmt.Errorf("vault has a balance but no shares")
		}
		n, err = deposit.MulUint64(InitialShareRate)
	} else {
		n, err = MulDiv(deposit, total.v, balance)
	}
	if err != nil {
		return Shares{}, err
	}
	if n.IsZero() {
		return Shares{}, fmt.Errorf("deposit too small for one share unit")
	}
	if _, err = total.v.Add(n); err != nil {
		return Shares{}, err
	}
	return Shares{n}, nil
}

// Redeem returns floor(shares × balance / total), the currency released for
// shares; the remainder stays in the vault.
func Redeem(shares Shares, balance Amount, total Shares) (Amount, error) {
	if shares.v.Cmp(total.v) > 0 {
		return Amount{}, ErrAmountUnderflow
	}
	return MulDiv(shares.v, balance, total.v)
}

// Ratio is an exact fraction Num/Den, for rates, penalties and duty factors.
type Ratio struct{ Num, Den uint64 }

// Apply returns floor(a × Num / Den).
func (r Ratio) Apply(a Amount) (Amount, error) { return MulDiv(a, Units(r.Num), Units(r.Den)) }

// Exceeds reports part/whole > Num/Den, i.e. part·Den > whole·Num, compared
// exactly in 256 bits (e.g. a two-thirds stake majority).
func (r Ratio) Exceeds(part, whole Amount) bool {
	var a, b uint256.Int
	a.Mul(part.u256(), uint256.NewInt(r.Den))
	b.Mul(whole.u256(), uint256.NewInt(r.Num))
	return a.Gt(&b)
}

// Rsh returns floor(a / 2^n), e.g. a halving reward schedule.
func (a Amount) Rsh(n uint) Amount {
	switch {
	case n >= 128:
		return Amount{}
	case n >= 64:
		return Amount{lo: a.hi >> (n - 64)}
	case n == 0:
		return a
	}
	return Amount{a.hi >> n, a.lo>>n | a.hi<<(64-n)}
}
