// Test assets only. Never send the password, decrypted JWK or signing key to a server.
const encode = b => btoa(String.fromCharCode(...new Uint8Array(b)))
const decode = s => Uint8Array.from(atob(s), c => c.charCodeAt(0))
const utf = new TextEncoder()
const api = crypto.subtle
async function key(password,salt){
  if(typeof password !== 'string' || password.length < 12) throw Error('备份密码至少 12 位')
  const material = await api.importKey('raw',utf.encode(password),'PBKDF2',false,['deriveKey'])
  return api.deriveKey({name:'PBKDF2',salt,iterations:600000,hash:'SHA-256'},material,
    {name:'AES-GCM',length:256},false,['encrypt','decrypt'])
}
const params = iv => ({name:'AES-GCM',iv,additionalData:utf.encode('WalletKit:GCK:v1')})
export async function createVault(password){
  const pair = await api.generateKey('Ed25519',true,['sign','verify'])
  const salt = crypto.getRandomValues(new Uint8Array(16))
  const iv = crypto.getRandomValues(new Uint8Array(12))
  const plain = utf.encode(JSON.stringify(await api.exportKey('jwk',pair.privateKey)))
  try {
    const data = await api.encrypt(params(iv),await key(password,salt),plain)
    return openVault(JSON.stringify({v:1,salt:encode(salt),iv:encode(iv),data:encode(data)}),password)
  } finally { plain.fill(0) }
}
export async function openVault(backup,password){
  if(typeof backup !== 'string'||backup.length>4096) throw Error('无效备份')
  const b = JSON.parse(backup)
  const salt = decode(b.salt), iv = decode(b.iv)
  if(b.v!==1 || salt.length!==16 || iv.length!==12) throw Error('无效备份')
  const plain = new Uint8Array(await api.decrypt(params(iv),await key(password,salt),decode(b.data)))
  try {
    const jwk = JSON.parse(new TextDecoder().decode(plain))
    const secret = await api.importKey('jwk',jwk,'Ed25519',false,['sign'])
    const publicKey = encode(decode(jwk.x.replaceAll('-','+').replaceAll('_','/')))
    return Object.freeze({backup,publicKey,sign:async bytes=>encode(await api.sign('Ed25519',secret,bytes))})
  } finally { plain.fill(0) }
}
