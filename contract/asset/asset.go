// Package asset exposes the chain ledger to Go VM contracts.
// Amounts use canonical decimal strings in smallest units.
package asset

import "github.com/lengzhao/vm/contractapi"

func BalanceOf(address string) (string, error) {
	return contractapi.CallAs[string]("asset", "BalanceOf", address)
}
func Collect(amount string) (string, error) {
	return contractapi.CallAs[string]("asset", "Collect", amount)
}
func Transfer(to, amount string) (string, error) {
	return contractapi.CallAs[string]("asset", "Transfer", to, amount)
}

func ObjectBalanceOf(id string) (string, error) {
	return contractapi.CallAs[string]("asset", "ObjectBalanceOf", id)
}
func DepositToObject(id, amount string) (string, error) {
	return contractapi.CallAs[string]("asset", "DepositToObject", id, amount)
}
func WithdrawFromObject(id, to, amount string) (string, error) {
	return contractapi.CallAs[string]("asset", "ObjectWithdraw", id, to, amount)
}
