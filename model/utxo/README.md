# UTXO owner index

The owner index is consensus state: each live output has a key under
`model/utxo/owner/` followed by the 32-byte owner and the 36-byte outpoint.
Genesis, transaction execution, minting and escrow update the index in the
same state transition as the output. Consequently snapshots and branch changes
carry the index with the UTXO set. `Coins` scans only the selected owner's
prefix and checks each indexed output; its work is proportional to that owner's
outputs and the underlying state reader's prefix lookup cost.

This changes genesis and subsequent state commitments. The UTXO model protocol
version is now `3/owner-index` (with the maturity suffix where applicable),
and composed protocols bind that descriptor. Existing chains require an
explicit coordinated migration or replay under a new chain identity; old
state must not be opened as this protocol. There is no automatic migration.
