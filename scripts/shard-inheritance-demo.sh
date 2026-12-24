#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export PYTHONPATH="$PWD/scripts"
dir=$(mktemp -d /tmp/gck-expansion.XXXXXX)
echo "$dir"
export SHARDNET_DIR="$dir/net" SHARDNET_BIN="$dir/bin" GOCHAINKIT_KEYSTORE_PASSWORD=local-test-only
net=scripts/shardnet.sh
trap '"$net" stop' EXIT
"$net" init --shards 1 --validators 4 --accounts 2 --genesis-delay 5s --delay-seconds 4 --publicity-slots 12 --create-fee 1000 --p2p-port 29900 --api-port 28900 --expand-port 40000
"$net" start
sleep 12
for parent in 1 3; do
 "$dir/bin/gochainkit-shard" create --network "$dir/net/network.json" --parent "$parent" --right --account 1
 python3 - "$parent" <<'PY'
import base64,json,sys,time,urllib.request,shard_wire
parent=int(sys.argv[1])
child=parent*2+1
def get(url):
    with urllib.request.urlopen(url,timeout=3) as r:
        return json.load(r)
root="http://127.0.0.1:28900"
for _ in range(90):
    topo=get(root+"/v1/shards/topology")
    shards={s['id']:s for s in topo['shards']}
    if child in shards and shards[child].get('api'):
        api='http://'+shards[child]['api']
        try:
            head=shard_wire.view(base64.b64decode(get(api+'/v1/chain/head')['data']))
            if head['Header']['Height']>=9:
                print("ready",child,head["Header"]["Height"],flush=True)
                break
        except OSError:
            pass
    time.sleep(1)
else:
    raise RuntimeError(topo)
k=2
start=shards[child]['activation']
assert start==shards[child]['registered']+12+(parent.bit_length()-1)*k
assert topo['rootFinal']>=shards[child]['registered']
offset=start-shards[parent]['activation']
def block(s,h):
    base='http://'+shards[s]['api']+'/v1/shards/'+str(s)
    bid=get(f'{base}/heights/{h}')['ids'][0]
    body=shard_wire.loads(base64.b64decode(get(base+'/blocks/'+bid)['raw']))
    assert (body['Header']['Type'],body['Header']['Version'])==(1,1), (s,h)
    return bytes.fromhex(bid),body
genesis,genesis_block=block(child,0)
assert genesis_block["Header"]["NeighborRefs"]==[block(parent,offset-k)[0],bytes(32),bytes(32)]
assert base64.b64decode(shards[child]["parentBlock"])==block(parent,offset-k)[0]
assert genesis.hex()==shards[child]['genesis']
for h in range(1,2*k+1):
    _,b=block(child,h)
    assert not b['Proof'] and b['Header'].get('ProducerIndex') is None, (child,h,b)
    assert b['Header']['NeighborRefs'][0]==block(parent,offset+h-k)[0],(child,h)
for h in range(k):
    assert block(parent,offset+h)[1]['Header']['NeighborRefs'][2]==bytes(32)
_,snapshot=block(parent,offset+k)
assert snapshot['Header']['NeighborRefs'][2]==genesis
signed=[]
for h in range(2*k+1,10):
    _,b=block(child,h)
    if b['Proof']:
        assert len(b['Proof'])==64 and b['Header'].get('ProducerIndex') is not None
        signed.append(h)
        assert b['Header']['Committee']==snapshot['Header']['Committee']
assert signed and signed[0]==2*k+1, ('first signature',signed)
print('verified',parent,'->',child,'activation',start,'genesis H-K, placeholder heights 1..4, signed heights',signed,flush=True)
PY
 "$dir/bin/gochainkit-shard" expand --network "$dir/net/network.json"
done
