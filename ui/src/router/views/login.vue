<script>
import Layout from '@layouts/main.vue'
import { authMethods } from '@state/helpers'
import appConfig from '@src/app.config'
import store from '@state/store'
import axios from 'axios'
import { passkeysSupported, getPasskey } from '@utils/passkey'

export default {
  page: {
    title: 'Log in',
    meta: [{ name: 'description', content: `Log in to ${appConfig.title}` }],
  },
  components: { Layout },
  data() {
    return {
      username: '',
      password: '',
      code: '',
      twoFactor: false, // the password was right, the server wants the authenticator code
      passkeys: passkeysSupported(),
      authError: null,
      tryingToLogIn: false,
      errorMessage: '',
    }
  },
  computed: {
    // button label when the server has OIDC_* set (from /api/system/status), else ''
    oidcName() {
      return (store.state.auth.initialized && store.state.auth.initialized.oidc) || ''
    },
    // only when a passkey exists for this address (from /api/system/status)
    showPasskey() {
      return this.passkeys && !!(store.state.auth.initialized && store.state.auth.initialized.passkey)
    },
    placeholders() {
      return process.env.NODE_ENV === 'production'
        ? {}
        : {
            username: 'Enter your username',
            password: 'Enter your password',
          }
    },
  },
  mounted() {
    store.dispatch('auth/systemInitialized') // fresh button flags (a passkey added or an account linked since the app loaded)
    // back from the OIDC provider: the server put the login (same as /api/login returns) in the fragment
    const hash = window.location.hash
    if (hash.startsWith('#oidc=')) {
      window.history.replaceState(null, '', window.location.pathname) // tokens out of the address bar/history
      const user = JSON.parse(decodeURIComponent(hash.slice('#oidc='.length)))
      store.commit('auth/SET_CURRENT_USER', user)
      store.dispatch('vehicles/fetchMasters')
      store.dispatch('users/me').then(() => this.$router.push({ name: 'home' }))
    }
    // OIDC_AUTO_LOGIN: straight to the provider (already logged in there = no prompt); not after an OIDC error,
    // and /login?local=1 shows the password form
    const status = store.state.auth.initialized
    if (!hash.startsWith('#oidc=') && status && status.oidcAuto && !this.$route.query.oidcError && !this.$route.query.local) {
      window.location.replace('/api/auth/oidc/login')
      return
    }
    if (this.$route.query.oidcError) {
      this.authError = true
      this.errorMessage = this.$route.query.oidcError
    }
  },
  methods: {
    ...authMethods,
    // Redirect to the originally requested page, or to the home page
    loggedIn() {
      this.tryingToLogIn = false
      store.dispatch('users/me').then(() => {
        this.$router.push(this.$route.query.redirectFrom || { name: 'home' })
      })
    },
    // passwordless: the passkey verifies the user (PIN, fingerprint, face), no 2FA code
    async passkeyLogIn() {
      this.authError = null
      this.errorMessage = ''
      try {
        const { data: options } = await axios.post('/api/auth/passkey/options')
        const { data: user } = await axios.post('/api/auth/passkey/login', await getPasskey(options))
        store.commit('auth/SET_CURRENT_USER', user)
        store.dispatch('vehicles/fetchMasters')
        this.loggedIn()
      } catch (error) {
        this.authError = error
        this.errorMessage = error.response?.data?.errors?.login || (error.name === 'NotAllowedError' ? 'cancelled' : error.message)
      }
    },
    // Try to log the user in with the username
    // and password they provided.
    tryToLogIn() {
      this.tryingToLogIn = true
      this.errorMessage = ''
      // Reset the authError if it existed.
      this.authError = null
      return this.logIn({
        username: this.username,
        password: this.password,
        code: this.code,
      })
        .then(() => this.loggedIn())
        .catch((error) => {
          this.tryingToLogIn = false
          // password right, 2FA on: step 2 shows only the code field (password managers fill it there)
          if (error.response?.status === 401 && error.response?.data?.twoFactor) {
            this.twoFactor = true
            this.$nextTick(() => this.$refs.code && this.$refs.code.focus())
            return
          }
          if (error.response?.data?.errors?.login) {
            this.errorMessage = error.response.data.errors.login
          }
          this.authError = error
        })
    },
  },
}
</script>

<template>
  <Layout>
    <form @submit.prevent="tryToLogIn">
      <template v-if="!twoFactor">
        <b-field label="Email"> <b-input v-model="username" tag="b-input" name="username" type="email" :placeholder="placeholders.username"/></b-field>
        <b-field label="Password">
          <b-input v-model="password" tag="b-input" name="password" type="password" :placeholder="placeholders.password" />
        </b-field>
      </template>
      <b-field v-else label="Code from your authenticator app">
        <!-- plain input: b-input overwrites autocomplete with "on"; one-time-code lets Vaultwarden/Bitwarden fill it -->
        <div class="control"><input ref="code" v-model="code" class="input" name="code" inputmode="numeric" autocomplete="one-time-code" maxlength="6" /></div>
      </b-field>
      <div class="buttons">
        <b-button tag="input" native-type="submit" :disabled="tryingToLogIn" type="is-primary" :value="twoFactor ? 'Verify' : 'Log in'" />
        <template v-if="!twoFactor">
          <b-button v-if="showPasskey" type="is-primary" @click="passkeyLogIn">Log in with passkey</b-button>
          <a v-if="oidcName" href="/api/auth/oidc/login" class="button is-primary">Log in with {{ oidcName }}</a>
        </template>
        <b-button v-else @click="twoFactor = false; code = ''; authError = null">Back</b-button>
      </div>
      <p v-if="authError"> There was an error logging in to your account. {{ errorMessage }} </p>
    </form>
  </Layout>
</template>
