package asset

// FeeRule is one fee table entry, in force from local height From.
type FeeRule struct {
	From uint64 `json:"from"`
	// GasPrice prices all gas in smallest units per gas; zero keeps the
	// gas schedule's price.
	GasPrice Amount `json:"gasPrice"`
}

// SuggestedCap adds a rounded-up quarter for a dynamic price. The signed
// cap never exceeds what the chain could reserve at the upper bound.
func SuggestedCap(reserve, maximum Amount) (Amount, error) {
	if maximum.IsZero() {
		return reserve, nil
	}
	extra, err := reserve.Div(Units(4))
	if err != nil {
		return Amount{}, err
	}
	_, lo := reserve.Parts()
	if lo%4 != 0 {
		extra, err = extra.Add(Units(1))
		if err != nil {
			return Amount{}, err
		}
	}
	cap, err := reserve.Add(extra)
	if err != nil || maximum.Less(cap) {
		return maximum, nil
	}
	return cap, nil
}
