package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	utxoclient "github.com/lengzhao/GoChainKit/client/utxo"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
	wallet "github.com/lengzhao/GoChainKit/wallet/utxo"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: gochainkit-wallet create|address|balance|send|sign|transaction|status [flags]  (UTXO node)\n       gochainkit-wallet account <command> [flags]  (sharded account platform; see `account help`)")
	}
	if args[0] == "account" {
		return runAccount(args[1:], os.Stdout, os.Stdin)
	}
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	directory := flags.String("keystore", "data/wallet-keys", "encrypted wallet directory")
	id := flags.String("key", "wallet", "wallet key ID")
	endpoint := flags.String("api", "http://127.0.0.1:8081", "node API URL")
	address := flags.String("address", "", "address for balance (optional) or recipient for send")
	amount := flags.Uint64("amount", 0, "transfer amount in integer base units")
	fee := flags.Uint64("fee", 0, "fee in integer base units")
	transaction := flags.String("id", "", "transaction ID")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	switch command {
	case "create", "address", "balance", "send", "sign", "transaction", "status":
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	print := func(v any) error { return json.NewEncoder(os.Stdout).Encode(v) }
	var client *utxoclient.Client
	if command != "create" && command != "address" && command != "sign" {
		c, err := utxoclient.NewClient(*endpoint)
		if err != nil {
			return err
		}
		client = c
	}
	if command == "status" {
		var out any
		if err := client.Request(ctx, "GET", "/v1/chain/head", nil, &out); err != nil {
			return err
		}
		return print(out)
	}
	if command == "transaction" {
		data, err := hex.DecodeString(*transaction)
		if err != nil || len(data) != 32 {
			return fmt.Errorf("transaction ID must be 64 hex characters")
		}
		var out map[string]json.RawMessage
		if err := client.Request(ctx, "GET", "/v1/transactions/"+strings.ToLower(*transaction), nil, &out); err != nil {
			return err
		}
		var got string
		if json.Unmarshal(out["id"], &got) != nil || !strings.EqualFold(got, *transaction) {
			return fmt.Errorf("transaction ID mismatch")
		}
		return print(out)
	}
	if command == "balance" && *address != "" {
		owner, err := asset.ParseAddress(*address)
		if err != nil {
			return err
		}
		out, err := client.Balance(ctx, owner)
		if err != nil {
			return err
		}
		return print(out)
	}
	store, err := keystore.NewEncryptedFile(keystore.FileConfig{Directory: *directory}, secret.Default())
	if err != nil {
		return err
	}
	if command == "create" {
		owner, err := suite.CreateAddress(ctx, store, keycap.ID(*id))
		if err != nil {
			return err
		}
		return print(map[string]string{"address": hex.EncodeToString(owner[:])})
	}
	key, closeKey, err := wallet.Open(ctx, store, keycap.ID(*id))
	if err != nil {
		return err
	}
	defer closeKey()
	if command == "sign" {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, (1<<20)+1))
		if err != nil {
			return err
		}
		signed, err := wallet.SignEncoded(ctx, key, data)
		if err != nil {
			return err
		}
		return print(signed)
	}
	owner := asset.AddressOf(key.PublicKey)
	if command == "address" {
		return print(map[string]string{"address": hex.EncodeToString(owner[:])})
	}
	if command == "balance" {
		out, err := client.Balance(ctx, owner)
		if err != nil {
			return err
		}
		return print(out)
	}
	to, err := asset.ParseAddress(*address)
	if err != nil {
		return err
	}
	network, err := client.Network(ctx)
	if err != nil {
		return err
	}
	balance, err := client.Balance(ctx, owner)
	if err != nil {
		return err
	}
	signed, err := wallet.BuildTransfer(ctx, network, key, to, *amount, *fee, balance.Coins)
	if err != nil {
		return err
	}
	out, err := client.SubmitWithLookup(ctx, signed.ID, signed.Data)
	if err != nil {
		return err
	}
	return print(out)
}
