package account_test

import (
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

func TestObjectLeaseVM(t *testing.T) {
	c := newChain(t)
	pkg := compile(t, `package contract
 import (
 "github.com/lengzhao/GoChainKit/contract/object"
 "github.com/lengzhao/GoChainKit/contract/asset"
 )
 func Create()(string,error){
 o,err:=object.CreateObject("coin");if err!=nil{return "",err}
 if err=o.Set("v",[]byte("first"));err!=nil{return "",err}
 if _,err=asset.Collect("100");err!=nil{return "",err}
 return asset.DepositToObject(o.ID(),"100")
 }
 func Write()error{return object.OpenObject("coin").Set("v",[]byte("new"))}
 func Erase()error{return object.OpenObject("coin").Delete("v")}
 func Extend(n uint64)error{return object.OpenObject("coin").Renew(n)}
 func Expiry()(uint64,error){return object.OpenObject("coin").ExpireHeight()}
 func Balance()(string,error){return asset.ObjectBalanceOf("coin")}
 func Take(to string)(string,error){return asset.WithdrawFromObject("coin",to,"10")}
 func Give(to string)error{return object.OpenObject("coin").Transfer(to)}
 func Destroy()error{return object.OpenObject("coin").Destroy()}
 func Read()([]byte,error){b,_,e:=object.OpenObject("coin").Get("v");return b,e}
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
