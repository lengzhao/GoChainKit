import {createVault,openVault} from './vault.mjs'
import assert from 'node:assert/strict'
import test from 'node:test'
test('GCK isolated keys, encrypted restore, wrong password and tamper rejection',async()=>{
  const p='local-test-only-password'
  const a=await createVault(p), b=await createVault(p)
  assert.notEqual(a.publicKey,b.publicKey)
  const c=await openVault(a.backup,p)
  assert.equal(a.publicKey,c.publicKey)
  const msg=new Uint8Array([1,2,3])
  const pub=await crypto.subtle.importKey('raw',Buffer.from(a.publicKey,'base64'),'Ed25519',false,['verify'])
  const sig=Buffer.from(await c.sign(msg),'base64')
  assert.ok(await crypto.subtle.verify('Ed25519',pub,sig,msg))
  msg[0]=0
  assert.ok(!await crypto.subtle.verify('Ed25519',pub,sig,msg))
  await assert.rejects(openVault(a.backup,p+'x'))
  const bad=JSON.parse(a.backup)
  bad.data=(bad.data.startsWith('A')?'B':'A')+bad.data.slice(1)
  await assert.rejects(openVault(JSON.stringify(bad),p))
})
