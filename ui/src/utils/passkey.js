// WebAuthn in the browser, no library: the server checks challenge, origin and signature (server/controllers/security.go)
const b64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
const unb64 = (s) => Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/')), (c) => c.charCodeAt(0))

export const passkeysSupported = () => !!window.PublicKeyCredential

// o = POST /api/me/passkeys/options
export async function createPasskey(o, name) {
  const cred = await navigator.credentials.create({
    publicKey: {
      challenge: unb64(o.challenge),
      rp: { id: o.rpId, name: 'Hammond' },
      user: { id: unb64(o.user.id), name: o.user.name, displayName: o.user.displayName || o.user.name },
      pubKeyCredParams: [{ type: 'public-key', alg: -7 }, { type: 'public-key', alg: -8 }, { type: 'public-key', alg: -257 }],
      excludeCredentials: o.exclude.map((id) => ({ type: 'public-key', id: unb64(id) })),
      authenticatorSelection: { residentKey: 'required', userVerification: 'required' },
      attestation: 'none',
    },
  })
  const pub = cred.response.getPublicKey && cred.response.getPublicKey()
  return { name, id: b64(cred.rawId), clientDataJSON: b64(cred.response.clientDataJSON), publicKey: pub ? b64(pub) : '' }
}

// o = POST /api/auth/passkey/options
export async function getPasskey(o) {
  const cred = await navigator.credentials.get({
    publicKey: { challenge: unb64(o.challenge), rpId: o.rpId, userVerification: 'required' },
  })
  return {
    id: b64(cred.rawId),
    clientDataJSON: b64(cred.response.clientDataJSON),
    authenticatorData: b64(cred.response.authenticatorData),
    signature: b64(cred.response.signature),
  }
}
