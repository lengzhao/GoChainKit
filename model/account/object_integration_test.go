package account_test

import (
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

func TestObjectLeaseVM(t *testing.T) {
	c := newChain(t)
	pkg := compile(t, `package contract
 import "github.com/lengzhao/vm/contractapi"
 func Create()(string,error){
 o,err:=contractapi.CreateObject("coin");if err!=nil{return "",err}
 if err=o.Set("v",[]byte("first"));err!=nil{return "",err}
 if _,err=contractapi.Collect("100");err!=nil{return "",err}
 if err=o.Deposit("100");err!=nil{return "",err};return o.Balance()
 }
 //vm:view
 func Account(to string)(string,error){return contractapi.BalanceOf(to)}
 func PayFail(to string)error{
 o:=contractapi.OpenObject("coin")
 if err:=o.Withdraw(to,"10");err!=nil{return err}
 return o.Deposit("999")
 }
 func Split()(string,error){
 a:=contractapi.OpenObject("coin")
 b,e:=contractapi.CreateObject("change");if e!=nil{return "",e}
 if e=a.Withdraw(contractapi.ContractAddress(),"25");e!=nil{return "",e}
 if e=b.Deposit("25");e!=nil{return "",e}
 return b.Balance()
 }
 func Merge()error{
 b:=contractapi.OpenObject("change")
 if e:=b.Withdraw(contractapi.ContractAddress(),"25");e!=nil{return e}
 if e:=contractapi.OpenObject("coin").Deposit("25");e!=nil{return e}
 return b.Destroy()
 }
 func Legacy()(string,error){return contractapi.CallAs[string]("asset","ObjectBalanceOf","coin")}
 func Write()error{return contractapi.OpenObject("coin").Set("v",[]byte("new"))}
 func Erase()error{return contractapi.OpenObject("coin").Delete("v")}
 func Extend(n uint64)error{return contractapi.OpenObject("coin").Renew(n)}
 //vm:view
 func Expiry()(uint64,error){return contractapi.OpenObject("coin").ExpireHeight()}
 //vm:view
 func Balance()(string,error){return contractapi.OpenObject("coin").Balance()}
 func Take(to string)error{return contractapi.OpenObject("coin").Withdraw(to,"10")}
 func Give(to string)error{return contractapi.OpenObject("coin").Transfer(to)}
 func Destroy()error{return contractapi.OpenObject("coin").Destroy()}
 func Read()([]byte,error){b,_,e:=contractapi.OpenObject("coin").Get("v");return b,e}
 `)
	addr := c.address(pkg)
	rs, _ := c.block(c.deployPackage(pkg, 15000000))
	if rs[0].Status != account.StatusSuccess {
		t.Fatal(rs[0])
	}
	call := func(status, name string, args ...any) *account.Receipt {
		t.Helper()
		tx := c.call(addr, 1000000, name, args...)
		if name == "Create" {
			tx = resign(t, c, tx, func(tx *account.Transaction) { tx.Allowance = asset.Units(100) })
		}
		rs, _ := c.block(tx)
		if rs[0].Status != status {
			t.Fatalf("%s: %+v", name, rs[0])
		}
		return rs[0]
	}
	call(account.StatusSuccess, "Create")
	expiry := c.height + 365*86400
	a, err := account.ContractAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := contract.EncodeCall("Balance")
	if err != nil {
		t.Fatal(err)
	}
	view, err := c.engine.QueryCall(t.Context(), core.NewMapState(c.state, ""), execContext{c.height}, account.EncodedCall(a, raw, 1000000))
	if err != nil || output[string](t, &view) != "100" || !view.Fee.IsZero() {
		t.Fatal(view, err)
	}
	call(account.StatusRevert, "Legacy")
	if b := output[string](t, call(account.StatusSuccess, "Split")); b != "25" {
		t.Fatal(b)
	}
	if b := output[string](t, call(account.StatusSuccess, "Balance")); b != "75" {
		t.Fatal(b)
	}
	call(account.StatusSuccess, "Merge")
	if b := output[string](t, call(account.StatusSuccess, "Balance")); b != "100" {
		t.Fatal(b)
	}
	call(account.StatusSuccess, "Read")
	if h := output[uint64](t, call(account.StatusSuccess, "Expiry")); h != expiry {
		t.Fatal(h)
	}
	call(account.StatusRevert, "Extend", uint64(5*365*86400))
	call(account.StatusRevert, "Extend", uint64(0))
	call(account.StatusRevert, "Extend", ^uint64(0))
	rs, _ = c.block(c.call(addr, 100000, "Extend", uint64(1000*86400)))
	if rs[0].Status != account.StatusOutOfGas || rs[0].GasUsed != 100000 {
		t.Fatal(rs[0])
	}
	if h := output[uint64](t, call(account.StatusSuccess, "Expiry")); h != expiry {
		t.Fatal("rent rollback", h)
	}
	call(account.StatusSuccess, "Extend", uint64(10))
	owner := asset.Address{42}
	to := string(account.SenderID(owner))
	// A caller entering through another VM must not inherit the signer’s ownership.
	relay := compile(t, `package contract
 import "github.com/lengzhao/vm/contractapi"
 func Take(target,to string)error{_,err:=contractapi.Call(target,"Take",to);return err}
 `)
	rs, _ = c.block(c.deployPackage(relay, 15000000))
	if rs[0].Status != account.StatusSuccess {
		t.Fatal(rs[0])
	}
	rs, _ = c.block(c.call(c.address(relay), 1000000, "Take", string(addr), to))
	if rs[0].Status != account.StatusRevert {
		t.Fatal("nested call spent signer funds", rs[0])
	}
	call(account.StatusRevert, "PayFail", to)
	if b := output[string](t, call(account.StatusSuccess, "Balance")); b != "100" {
		t.Fatal("partial withdrawal", b)
	}
	if b := output[string](t, call(account.StatusSuccess, "Account", to)); b != "0" {
		t.Fatal("partial credit", b)
	}
	call(account.StatusSuccess, "Take", to)
	call(account.StatusSuccess, "Give", to)
	call(account.StatusRevert, "Take", to)
	call(account.StatusRevert, "Destroy")
	balance := func() asset.Amount {
		b, e := account.Balance(t.Context(), core.NewMapState(c.state, ""), owner)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	c.height = expiry - 1
	c.block()
	if balance() != asset.Units(10) {
		t.Fatal(balance())
	}
	c.height = expiry + 8
	c.block()
	if balance() != asset.Units(10) {
		t.Fatal("refund before expiry", balance())
	}
	c.block()
	if balance() != asset.Units(100) {
		t.Fatal("missing expiry refund", balance())
	}
	call(account.StatusRevert, "Write")
	call(account.StatusRevert, "Erase")
	call(account.StatusRevert, "Destroy")
	call(account.StatusRevert, "Extend", uint64(1))
	call(account.StatusRevert, "Read")
	call(account.StatusRevert, "Balance")
	call(account.StatusSuccess, "Create")
	// A third party may pay for renewal, but cannot exceed the remaining term.
	target := c.height + 1 + 5*365*86400
	call(account.StatusSuccess, "Extend", target-(c.height+365*86400))
	if h := output[uint64](t, call(account.StatusSuccess, "Expiry")); h != target {
		t.Fatal(h)
	}
	call(account.StatusRevert, "Extend", uint64(3))
	before := c.account()
	rs, fees := c.block(c.call(addr, 1000000, "Destroy"))
	if rs[0].Status != account.StatusSuccess || u64(c.account().Balance)+fees != u64(before.Balance)+100 {
		t.Fatal("wrong destruction refund", rs[0])
	}
}
