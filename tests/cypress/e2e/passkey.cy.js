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
    cy.wrap(
      cdp('WebAuthn.enable').then(() =>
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
    cy.intercept('POST', '/api/me/passkeys').as('add')
    cy.contains('.box', 'Login security').within(() => {
      cy.get('input[type=password]').type(password, { log: false })
      cy.get('input[placeholder^="Name"]').type('Cypress key')
      cy.contains('button', 'Add for localhost').click()
    })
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
  const status = (req) => req.reply((res) => { res.body = { ...res.body, oidc: 'Authentik', oidcAuto: true } })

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
