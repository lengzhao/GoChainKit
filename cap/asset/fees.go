package asset

// FeeRule is one fee table entry, in force from local height From.
type FeeRule struct {
	From uint64 `json:"from"`
	// GasPrice prices all gas in smallest units per gas; zero keeps the
	// gas schedule's price.
	GasPrice Amount `json:"gasPrice"`
}
