package accountclient

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	q "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/model/account"
)

func TestContractSnapshotCommitments(t *testing.T) {
	pub, err := account.NewPublication([]byte("package contract"), [32]byte{1}, [32]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	addr := pub.Address()
	at := strings.Repeat("ab", 32)
	abi := json.RawMessage(`{"version":3}`)
	hex := func(x [32]byte) string { return fmt.Sprintf("%x", x) }
	for _, scenario := range []string{"Active", "Pending", "source", "abi", "shard", "anchor", "address"} {
		t.Run(scenario, func(t *testing.T) {
			m := q.Source{Address: hex(addr), Compiler: hex(pub.Compiler), Runtime: hex(pub.Runtime), SourceHash: hex(sha256.Sum256(pub.Source)), ABIHash: hex(sha256.Sum256(abi)), Status: "Active"}
			if scenario == "Pending" {
				m.Status = "Pending"
			}
			calls := 0
			get := func(_ context.Context, path string, out any) error {
				calls++
				if calls > 3 {
					t.Fatal("extra request")
				}
				want := "contracts/" + hex(addr) + []string{"", "/source?at=" + at, "/abi?at=" + at}[calls-1]
				if path != want {
					t.Fatalf("got %s want %s", path, want)
				}
				v := map[string]any{"at": at, "shard": 2, "contract": m}
				if calls == 2 {
					v["source"] = pub.Source
					switch scenario {
					case "source":
						v["source"] = []byte("changed")
					case "shard":
						v["shard"] = 1
					case "anchor":
						v["at"] = strings.Repeat("aa", 32)
					case "address":
						v["contract"] = q.Source{Address: "wrong"}
					}
				}
				if calls == 3 {
					v["abi"] = abi
					if scenario == "abi" {
						v["abi"] = json.RawMessage(`{}`)
					}
				}
				raw, err := json.Marshal(v)
				if err != nil {
					return err
				}
				return json.Unmarshal(raw, out)
			}
			snap, err := LoadContract(t.Context(), get, 2, addr, "")
			switch scenario {
			case "Active":
				if err != nil || calls != 3 || string(snap.ABI) != string(abi) {
					t.Fatal(calls, err)
				}
			case "Pending":
				if err != nil || calls != 2 || len(snap.ABI) != 0 {
					t.Fatal(calls, err)
				}
			default:
				if err == nil || snap.At != "" {
					t.Fatal("accepted inconsistent snapshot")
				}
			}
		})
	}
}
