// Passkeys in a real browser: Chrome's virtual authenticator (DevTools protocol) stands in for the phone /
// fingerprint. Checks the browser half (base64url, challenge, getPublicKey) that the Go test can't see.
// localhost, not 127.0.0.1: an IP address can't be a passkey's RP ID. transport usb: Chrome has its own
// "internal" authenticator and allows only one.
const email = 'admin@example.com'
const password = 'smoke-test-pass'
const cdp = (command, params = {}) => Cypress.automation('remote:debugger:protocol', { command, params })

describe('passkeys', { baseUrl: 'http://localhost:3000' }, () => {
  before(() => {
    cy.request('/api/system/status').then(({ body }) => {
      if (!body.initialized) {
        cy.request('POST', '/api/auth/initialize', { name: 'Admin', email, password, currency: 'EUR', distanceUnit: 1 })
      }
    })
    // Cypress runs this twice (127.0.0.1 -> localhost reloads the runner): disable first drops the earlier key. With two,
    // both make a passkey, the server knows one, and the login fails with 403 when the other one answers
    cy.wrap(
      cdp('WebAuthn.disable').then(() => cdp('WebAuthn.enable')).then(() =>
        cdp('WebAuthn.addVirtualAuthenticator', {
          options: { protocol: 'ctap2', transport: 'usb', hasResidentKey: true, hasUserVerification: true,
                     isUserVerified: true, automaticPresenceSimulation: true },
        })
      )
    )
  })

  it('adds a passkey in the settings, then logs in with it without password', () => {
    cy.visit('/login')
    cy.get('input[name=username]', { timeout: 10000 }).type(email)
    cy.get('input[name=password]').type(password, { log: false })
    cy.get('form input[type=submit]').click()
    cy.location('pathname').should('eq', '/')
    cy.visit('/settings')
    cy.intercept('POST', '/api/me/passkeys/options').as('options')
    cy.intercept('POST', '/api/me/passkeys').as('add')
    // a failure here shows its message in a toast: put it into the test error
    cy.on('fail', (err) => {
      err.message += ` | toast: ${Cypress.$('.toast').text() || '(none)'}`
      throw err
    })
    cy.contains('.box', 'Login security').within(() => {
      cy.get('input[type=password]').type(password, { log: false })
      cy.get('input[placeholder^="Name"]').type('Cypress key')
      cy.contains('button', 'Add for localhost').click()
    })
    cy.wait('@options').its('response.statusCode').should('eq', 200)
    cy.wait('@add').its('response.statusCode').should('eq', 201)
    cy.contains('.box', 'Login security').should('contain', 'Cypress key')

    cy.contains('.navbar a', 'Log out').click()
    cy.location('pathname').should('eq', '/login')
    cy.intercept('POST', '/api/auth/passkey/login').as('pk')
    cy.contains('button', 'Log in with passkey').click()
    cy.wait('@pk').its('response.statusCode').should('eq', 200)
    cy.location('pathname').should('eq', '/')
  })
})

describe('login page with OIDC_AUTO_LOGIN', () => {
  const status = (req) => req.continue((res) => { res.body = { ...res.body, oidc: 'Authentik', oidcAuto: true } })

  it('goes straight to the provider; ?local=1 keeps the password form', () => {
    cy.intercept('GET', '/api/system/status', status)
    cy.intercept('GET', '/api/auth/oidc/login', { statusCode: 200, body: 'provider' }).as('oidc')
    cy.visit('/login')
    cy.wait('@oidc')
    cy.location('pathname').should('eq', '/api/auth/oidc/login')

    cy.intercept('GET', '/api/system/status', status)
    cy.visit('/login?local=1')
    cy.get('input[name=password]').should('be.visible')
    cy.contains('a', 'Log in with Authentik')
  })
})

// RFC 6238 in the browser (the spec runs there): what a password manager fills in
const totp = async (secret, step) => {
  const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'
  let bits = ''
  for (const ch of secret) bits += alphabet.indexOf(ch).toString(2).padStart(5, '0')
  const key = Uint8Array.from(bits.match(/.{8}/g), (b) => parseInt(b, 2))
  const msg = new Uint8Array(8)
  new DataView(msg.buffer).setUint32(4, step)
  const k = await crypto.subtle.importKey('raw', key, { name: 'HMAC', hash: 'SHA-1' }, false, ['sign'])
  const h = new Uint8Array(await crypto.subtle.sign('HMAC', k, msg))
  const o = h[19] & 15
  return String((new DataView(h.buffer).getUint32(o) & 0x7fffffff) % 1000000).padStart(6, '0')
}

describe('2FA login', () => {
  it('asks for the code in a second step with only the code field', () => {
    const user = { email: `twofa-${Date.now()}@example.com`, password: 'twofa-password1' } // new user per attempt (retries)
    cy.request('POST', '/api/login', { email: 'admin@example.com', password: 'smoke-test-pass' }).then(({ body }) =>
      cy.request({ method: 'POST', url: '/api/register', headers: { Authorization: body.token }, body: { name: '2FA', ...user } }))
    cy.request('POST', '/api/login', user).then(({ body }) => {
      const headers = { Authorization: body.token }
      cy.request({ method: 'POST', url: '/api/me/2fa/setup', headers, body: { password: user.password } }).then(({ body: st }) => {
        const step = Math.floor(Date.now() / 30000)
        cy.wrap(null).then(() => totp(st.secret, step)).then((code) =>
          cy.request({ method: 'POST', url: '/api/me/2fa/enable', headers, body: { code } }))
        cy.visit('/login?local=1')
        cy.get('input[name=username]', { timeout: 10000 }).type(user.email)
        cy.get('input[name=password]').type(user.password, { log: false })
        cy.get('form input[type=submit]').click()
        cy.get('input[name=code]').should('be.visible').and('have.attr', 'autocomplete', 'one-time-code')
        cy.get('input[name=username]').should('not.exist')
        cy.get('input[name=password]').should('not.exist')
        cy.contains('There was an error').should('not.exist')
        cy.wrap(null).then(() => totp(st.secret, step + 1)).then((code) => cy.get('input[name=code]').type(code))
        cy.get('form input[type=submit][value=Verify]').click()
        cy.location('pathname').should('eq', '/')
      })
    })
  })
})
