package asset

// FeeRule is one fee table entry, in force from local height From.
type FeeRule struct {
	From uint64 `json:"from"`
	// Transfer and CrossTransfer are the minimum Fee of a local and of a
	// cross-shard transfer; zero means no minimum.
	Transfer      Amount `json:"transfer"`
	CrossTransfer Amount `json:"crossTransfer"`
	// GasPrice prices contract gas in smallest units per gas; zero keeps the
	// gas schedule's price.
	GasPrice Amount `json:"gasPrice"`
}
