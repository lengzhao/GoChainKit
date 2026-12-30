import assert from 'node:assert/strict'
export const valid = [
  ['0.1','100000000000000000'],
  ['1.25','1250000000000000000'],
  ['0.000000000000000001','1'],
  ['123.456789012345678901','123456789012345678901'],
  ['1.250000000000000000','1250000000000000000','1.25'],
  ['340282366920938463463.374607431768211455',String((1n<<128n)-1n)]
]
export const invalid = ['0','0.00','-1','1e2','1.0000000000000000000','0.0000000000000000001','340282366920938463463.374607431768211456','+2','1.','.1','']
globalThis.document={getElementById:()=>({}),querySelectorAll:()=>[]}
globalThis.localStorage={getItem:()=>null}
const {units,coins}=await import('../examples/gck/app.mjs')
for(const [s,raw,expected=s] of valid){
  assert.equal(units(s),BigInt(raw))
  assert.equal(coins(raw),expected)
}
for(const s of invalid)assert.throws(()=>units(s),s)
console.log('wallet decimal vectors passed',valid.length,invalid.length)
