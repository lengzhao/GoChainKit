package asset

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"math/rand/v2"
	"strings"
	"testing"
)

const maxDec = "340282366920938463463374607431768211455"

var (
	two64 = AmountFromParts(1, 0)
	bigM  = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
)

func toBig(a Amount) *big.Int {
	hi, lo := a.Parts()
	v := new(big.Int).Lsh(new(big.Int).SetUint64(hi), 64)
	return v.Or(v, new(big.Int).SetUint64(lo))
}

// TestAmountVectors pins the decimal, binary and JSON encodings of the
// boundary values of docs/sharding/asset-amount.md §5.1.
func TestAmountVectors(t *testing.T) {
	for _, c := range []struct {
		a        Amount
		dec, hex string
	}{
		{Amount{}, "0", "00000000000000000000000000000000"},
		{Units(1), "1", "00000000000000000000000000000001"},
		{Units(^uint64(0)), "18446744073709551615", "0000000000000000ffffffffffffffff"},
		{two64, "18446744073709551616", "00000000000000010000000000000000"},
		{Coin, "1000000000000000000", "00000000000000000de0b6b3a7640000"},
		{MaxAmount, maxDec, "ffffffffffffffffffffffffffffffff"},
	} {
		if c.a.String() != c.dec || hex.EncodeToString(c.a.Bytes()) != c.hex {
			t.Fatalf("%s: got %s %x", c.dec, c.a, c.a.Bytes())
		}
		if p, err := ParseAmount(c.dec); err != nil || p != c.a {
			t.Fatalf("parse %s: %v %v", c.dec, p, err)
		}
		raw, _ := hex.DecodeString(c.hex)
		if b, err := AmountFromBytes(raw); err != nil || b != c.a {
			t.Fatalf("bytes %s: %v", c.hex, err)
		}
		j, _ := json.Marshal(c.a)
		if string(j) != `"`+c.dec+`"` {
			t.Fatalf("json %s", j)
		}
		var back Amount
		if err := json.Unmarshal(j, &back); err != nil || back != c.a {
			t.Fatalf("json round trip %s: %v", j, err)
		}
		if got := toBig(c.a).String(); got != c.dec {
			t.Fatalf("big %s", got)
		}
	}
}

// Every non-canonical or out-of-range spelling is refused.
func TestAmountRejectsNonCanonical(t *testing.T) {
	for _, s := range []string{"", "00", "01", "-1", "+1", " 1", "1 ", "1.0", "1e3", "0x10", "1_000",
		"340282366920938463463374607431768211456", "999999999999999999999999999999999999999", "1" + strings.Repeat("0", 39)} {
		if _, err := ParseAmount(s); err == nil {
			t.Fatalf("parsed %q", s)
		}
		var a Amount
		if err := json.Unmarshal([]byte(`"`+s+`"`), &a); err == nil {
			t.Fatalf("json parsed %q", s)
		}
	}
	if _, err := ParseAmount(maxDec[:38] + "6"); !errors.Is(err, ErrAmountOverflow) {
		t.Fatalf("M+1: %v", err)
	}
	// Bare JSON numbers might pass through a float elsewhere: refused.
	for _, s := range []string{`1`, `0`, `1.5`, `1e18`, `null`, `true`} {
		var a Amount
		if err := json.Unmarshal([]byte(s), &a); err == nil {
			t.Fatalf("json accepted %s", s)
		}
	}
	// 8-byte (legacy uint64) and other wrong lengths.
	for _, n := range []int{0, 8, 15, 17, 24} {
		if _, err := AmountFromBytes(make([]byte, n)); err == nil {
			t.Fatalf("decoded %d bytes", n)
		}
	}
}

func TestAmountArithmeticBoundaries(t *testing.T) {
	must := func(a Amount, err error) Amount {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	if must(Units(^uint64(0)).Add(Units(1))) != two64 {
		t.Fatal("carry into the high word")
	}
	if must(two64.Sub(Units(1))) != Units(^uint64(0)) {
		t.Fatal("borrow from the high word")
	}
	if _, err := MaxAmount.Add(Units(1)); !errors.Is(err, ErrAmountOverflow) {
		t.Fatal("M+1 accepted")
	}
	if _, err := (Amount{}).Sub(Units(1)); !errors.Is(err, ErrAmountUnderflow) {
		t.Fatal("0-1 accepted")
	}
	if must(MaxAmount.Sub(MaxAmount)) != (Amount{}) || must(MaxAmount.Add(Amount{})) != MaxAmount {
		t.Fatal("identity")
	}
	if _, err := two64.Mul(two64); !errors.Is(err, ErrAmountOverflow) {
		t.Fatal("2^64·2^64 accepted")
	}
	sq := must(Units(^uint64(0)).Mul(Units(^uint64(0))))
	if toBig(sq).Cmp(new(big.Int).Mul(toBig(Units(^uint64(0))), toBig(Units(^uint64(0))))) != 0 {
		t.Fatal("(2^64-1)^2")
	}
	// Full 256-bit intermediate: only the quotient must fit.
	if must(MulDiv(MaxAmount, MaxAmount, MaxAmount)) != MaxAmount {
		t.Fatal("M·M/M")
	}
	if must(MulDiv(MaxAmount, Units(10_000), Units(10_000))) != MaxAmount {
		t.Fatal("M·10^4/10^4")
	}
	if _, err := MulDiv(MaxAmount, Units(2), Units(1)); !errors.Is(err, ErrAmountOverflow) {
		t.Fatal("2M accepted")
	}
	if _, err := MulDiv(Units(1), Units(1), Amount{}); !errors.Is(err, ErrDivisionByZero) {
		t.Fatal("division by zero")
	}
	if must(MulDiv(Units(7), Units(1), Units(2))) != Units(3) {
		t.Fatal("rounds down")
	}
	if MaxAmount.Rsh(127) != Units(1) || MaxAmount.Rsh(128) != (Amount{}) || MaxAmount.Rsh(64) != Units(^uint64(0)) || two64.Rsh(1) != AmountFromParts(0, 1<<63) {
		t.Fatal("rsh")
	}
	if !Units(1).Less(two64) || two64.Less(Units(^uint64(0))) || MaxAmount.Cmp(MaxAmount) != 0 {
		t.Fatal("compare")
	}
}

// TestAmountMatchesBigInt cross-checks every operation against math/big on
// random values biased toward word boundaries.
func TestAmountMatchesBigInt(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	edges := []uint64{0, 1, 2, 1<<63 - 1, 1 << 63, ^uint64(0) - 1, ^uint64(0)}
	word := func() uint64 {
		if r.IntN(3) == 0 {
			return edges[r.IntN(len(edges))]
		}
		return r.Uint64() >> r.IntN(64)
	}
	rnd := func() Amount { return AmountFromParts(word(), word()) }
	check := func(op string, got Amount, err error, want *big.Int) {
		t.Helper()
		fits := want.Sign() >= 0 && want.Cmp(bigM) <= 0
		if fits != (err == nil) || fits && toBig(got).Cmp(want) != 0 {
			t.Fatalf("%s: got %s %v, want %s", op, got, err, want)
		}
	}
	for range 20_000 {
		a, b, d := rnd(), rnd(), rnd()
		A, B, D := toBig(a), toBig(b), toBig(d)
		s, err := a.Add(b)
		check("add", s, err, new(big.Int).Add(A, B))
		s, err = a.Sub(b)
		check("sub", s, err, new(big.Int).Sub(A, B))
		s, err = a.Mul(b)
		check("mul", s, err, new(big.Int).Mul(A, B))
		if d.IsZero() {
			continue
		}
		s, err = MulDiv(a, b, d)
		check("muldiv", s, err, new(big.Int).Quo(new(big.Int).Mul(A, B), D))
		if a.Cmp(b) != A.Cmp(B) {
			t.Fatal("cmp")
		}
		n := uint(r.IntN(130))
		if toBig(a.Rsh(n)).Cmp(new(big.Int).Rsh(A, n)) != 0 {
			t.Fatal("rsh")
		}
		if got, err := ParseAmount(a.String()); err != nil || got != a || a.String() != A.String() {
			t.Fatal("decimal round trip", a)
		}
		if got, err := ParseCoins(a.Coins()); err != nil || got != a {
			t.Fatal("coin round trip", a.Coins(), err)
		}
	}
}

func TestCoins(t *testing.T) {
	for _, c := range []struct{ in, units, out string }{
		{"1.25", "1250000000000000000", "1.25"},
		{"0.000000000000000001", "1", "0.000000000000000001"},
		{"0", "0", "0"},
		{"000.5", "500000000000000000", "0.5"},
		{"1.000000000000000000", "1000000000000000000", "1"},
		{"340282366920938463463.374607431768211455", maxDec, "340282366920938463463.374607431768211455"},
		{"34028236692093846.346337460743176821", "34028236692093846346337460743176821", "34028236692093846.346337460743176821"},
	} {
		a, err := ParseCoins(c.in)
		if err != nil || a.String() != c.units || a.Coins() != c.out {
			t.Fatalf("%s: %s %s %v", c.in, a, a.Coins(), err)
		}
	}
	for _, s := range []string{"", ".5", "1.", "-1", "+1", "1e18", "1,000", " 1", "1.2.3", "0.0000000000000000001", "340282366920938463463.374607431768211456"} {
		if _, err := ParseCoins(s); err == nil {
			t.Fatalf("parsed %q", s)
		}
	}
}

// TestShareCapacity checks the vault rules of asset-amount.md §1–2: the
// 1:10,000 first issue, its capacity floor(M/10,000), rounding down and the
// remainder staying in the vault.
func TestShareCapacity(t *testing.T) {
	limit, _ := MaxAmount.Div(Units(InitialShareRate))
	if limit.Coins() != "34028236692093846.346337460743176821" {
		t.Fatalf("first-deposit cap %s", limit.Coins())
	}
	s, err := Issue(limit, Amount{}, Shares{})
	if err != nil || s.Units().Cmp(limit) <= 0 {
		t.Fatal("cap rejected", err)
	}
	over, _ := limit.Add(Units(1))
	if _, err = Issue(over, Amount{}, Shares{}); !errors.Is(err, ErrAmountOverflow) {
		t.Fatal("cap+1 accepted", err)
	}
	// 1.25 coins into an empty vault: 12,500 shares of 10^18 units.
	dep, _ := ParseCoins("1.25")
	s, err = Issue(dep, Amount{}, Shares{})
	if err != nil || s.String() != "12500000000000000000000" || s.Units().Coins() != "12500" {
		t.Fatalf("first issue %s %v", s, err)
	}
	balance, total := dep, s
	// A reward raises the balance only; the share count stays.
	balance, _ = balance.Add(Coin)
	// A 1/3 penalty, rounded down; the remainder stays in the vault.
	cut, _ := (Ratio{Num: 1, Den: 3}).Apply(balance)
	balance, _ = balance.Sub(cut)
	// The same deposit now buys floor(dep·total/balance) shares.
	more, err := Issue(dep, balance, total)
	want := new(big.Int).Quo(new(big.Int).Mul(toBig(dep), toBig(total.Units())), toBig(balance))
	if err != nil || toBig(more.Units()).Cmp(want) != 0 {
		t.Fatalf("second issue %s want %s %v", more, want, err)
	}
	balance, _ = balance.Add(dep)
	total, _ = total.Add(more)
	// Redeeming everything returns the whole balance; partial redemptions
	// round down and leave the dust in the vault.
	part, _ := Redeem(more, balance, total)
	if part.Cmp(dep) > 0 {
		t.Fatal("redeemed more than deposited")
	}
	all, err := Redeem(total, balance, total)
	if err != nil || all != balance {
		t.Fatal("last redemption", all, err)
	}
	if _, err = Redeem(SharesOf(MaxAmount), balance, total); err == nil {
		t.Fatal("redeemed more shares than issued")
	}
	if _, err = Issue(Units(1), MaxAmount, SharesOf(Units(1))); err == nil {
		t.Fatal("zero-share deposit accepted")
	}
	// Share totals past M are refused even if one issue fits.
	if _, err = Issue(Units(1), Units(1), SharesOf(MaxAmount)); err == nil {
		t.Fatal("share total overflow accepted")
	}
	if _, err = Issue(Units(1), Units(1), Shares{}); err == nil {
		t.Fatal("balance without shares accepted")
	}
}

func TestRatioExceeds(t *testing.T) {
	twoThirds := Ratio{Num: 2, Den: 3}
	third, _ := MaxAmount.Div(Units(3)) // M is divisible by 3
	twice, _ := third.MulUint64(2)
	if twoThirds.Exceeds(twice, MaxAmount) {
		t.Fatal("exactly 2/3 of M is not more than 2/3")
	}
	if !twoThirds.Exceeds(MaxAmount, MaxAmount) || !twoThirds.Exceeds(Units(1), Units(1)) || twoThirds.Exceeds(Units(2), Units(3)) || !twoThirds.Exceeds(Units(3), Units(4)) {
		t.Fatal("ratio")
	}
}
