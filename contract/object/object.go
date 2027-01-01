// Package object extends the VM handle with GoChainKit lease operations.
package object

import "github.com/lengzhao/vm/contractapi"

type leaseUnavailable struct{}

func (leaseUnavailable) Error() string { return "default object has no lease" }

type Handle struct{ contractapi.Object }

func OpenObject(id string) Handle { return Handle{contractapi.OpenObject(id)} }
func CreateObject(id string) (Handle, error) {
	o, e := contractapi.CreateObject(id)
	return Handle{o}, e
}
func (o Handle) ExpireHeight() (uint64, error) {
	if o.ID() == "" {
		return 0, leaseUnavailable{}
	}
	data, _, err := o.Get("\x00gck/expiry")
	var h uint64
	for _, b := range data {
		h = h<<8 | uint64(b)
	}
	return h, err
}
func (o Handle) Renew(blocks uint64) error {
	if o.ID() == "" {
		return leaseUnavailable{}
	}
	data := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		data[i] = byte(blocks)
		blocks >>= 8
	}
	return o.Set("\x00gck/renew", data)
}
