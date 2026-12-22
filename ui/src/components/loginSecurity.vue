<script>
// Settings → Login security: authenticator app (2FA), passkeys, link to the OIDC provider (server/controllers/security.go)
import axios from 'axios'
import { parseAndFormatDateTime } from '@utils/format-date'
import { passkeysSupported, createPasskey } from '@utils/passkey'

export default {
  data() {
    return {
      sec: null,
      password: '',
      setup: null, // { secret, uri } while 2FA is being set up
      code: '',
      passkeyName: '',
      busy: false,
      host: window.location.hostname,
      passkeysSupported: passkeysSupported(),
    }
  },
  mounted() {
    this.load()
    if (this.$route.query.oidcLinked) this.toast('Login linked', 'is-success')
  },
  methods: {
    parseAndFormatDateTime,
    load() {
      return axios.get('/api/me/security').then(({ data }) => (this.sec = data))
    },
    toast(message, type = 'is-danger') {
      this.$buefy.toast.open({ message, type, duration: 5000 })
    },
    // every change needs the password; errors come as { errors: { security } }
    run(fn) {
      if (this.busy) return
      this.busy = true
      return Promise.resolve()
        .then(fn)
        .catch((e) => this.toast(e.response?.data?.errors?.security || e.message || 'Failed'))
        .finally(() => {
          this.busy = false
        })
    },
    startTotp() {
      this.run(() => axios.post('/api/me/2fa/setup', { password: this.password }).then(({ data }) => (this.setup = data)))
    },
    enableTotp() {
      this.run(() =>
        axios.post('/api/me/2fa/enable', { code: this.code }).then(() => {
          this.setup = null
          this.code = ''
          this.toast('2FA is on: the login now also asks for the code', 'is-success')
          return this.load()
        })
      )
    },
    disableTotp() {
      this.run(() => axios.post('/api/me/2fa/disable', { password: this.password }).then(this.load))
    },
    addPasskey() {
      this.run(async () => {
        const { data } = await axios.post('/api/me/passkeys/options', { password: this.password })
        await axios.post('/api/me/passkeys', await createPasskey(data, this.passkeyName || 'Passkey'))
        this.passkeyName = ''
        this.toast('Passkey added for ' + this.host, 'is-success')
        return this.load()
      })
    },
    removePasskey(k) {
      this.$buefy.dialog.confirm({
        message: `Remove the passkey "${k.name}"?`,
        type: 'is-danger',
        onConfirm: () => this.run(() => axios.delete('/api/me/passkeys/' + k.id).then(this.load)),
      })
    },
    linkOidc() {
      this.run(() => axios.post('/api/me/oidc/link', { password: this.password }).then(({ data }) => (window.location.href = data.url)))
    },
    unlinkOidc() {
      this.run(() => axios.delete('/api/me/oidc').then(this.load))
    },
  },
}
</script>

<template>
  <div v-if="sec" class="box">
    <h1 class="subtitle">Login security</h1>
    <b-field label="Current password" message="Needed for every change here">
      <b-input v-model="password" type="password" password-reveal autocomplete="current-password"></b-input>
    </b-field>

    <h2 class="has-text-weight-semibold mt-4">Authenticator app (2FA)</h2>
    <template v-if="sec.totpEnabled">
      <p>On: the login asks for a code after the password.</p>
      <b-button class="mt-2" type="is-danger" outlined :disabled="busy" @click="disableTotp">Turn off</b-button>
    </template>
    <template v-else-if="setup">
      <p>Add this key in your authenticator app (Vaultwarden, Aegis, …), or <a :href="setup.uri">open it in the app</a>:</p>
      <p class="my-2"><code style="word-break: break-all">{{ setup.secret }}</code></p>
      <b-field label="Code from the app">
        <div class="control"><input v-model="code" class="input" inputmode="numeric" autocomplete="one-time-code" maxlength="6" /></div>
        <p class="control"><b-button type="is-primary" :disabled="busy" @click="enableTotp">Turn on</b-button></p>
      </b-field>
    </template>
    <template v-else>
      <p>Off.</p>
      <b-button class="mt-2" type="is-primary" :disabled="busy" @click="startTotp">Set up</b-button>
    </template>

    <h2 class="has-text-weight-semibold mt-5">Passkeys</h2>
    <p class="help">Log in without password or code. A passkey works only on the address it was added on.</p>
    <table v-if="sec.passkeys.length" class="table is-fullwidth mt-2">
      <tr v-for="k in sec.passkeys" :key="k.id">
        <td>
          <strong>{{ k.name }}</strong><br />
          <small>{{ k.rpId }} · {{ k.lastUsedAt ? 'used ' + parseAndFormatDateTime(k.lastUsedAt) : 'never used' }}</small>
        </td>
        <td class="has-text-right" style="vertical-align: middle">
          <b-button size="is-small" type="is-danger" outlined @click="removePasskey(k)">Remove</b-button>
        </td>
      </tr>
    </table>
    <b-field v-if="passkeysSupported" class="mt-2">
      <b-input v-model="passkeyName" placeholder="Name, e.g. Phone" expanded></b-input>
      <p class="control"><b-button type="is-primary" :disabled="busy" @click="addPasskey">Add for {{ host }}</b-button></p>
    </b-field>
    <p v-else class="help is-danger">This browser does not support passkeys.</p>

    <template v-if="sec.oidcName">
      <h2 class="has-text-weight-semibold mt-5">{{ sec.oidcName }}</h2>
      <template v-if="sec.oidcLinked">
        <p>Linked: "Log in with {{ sec.oidcName }}" logs you in.</p>
        <b-button class="mt-2" type="is-danger" outlined :disabled="busy" @click="unlinkOidc">Unlink</b-button>
      </template>
      <template v-else>
        <p>Not linked.</p>
        <b-button class="mt-2" type="is-primary" :disabled="busy" @click="linkOidc">Link with {{ sec.oidcName }}</b-button>
      </template>
    </template>
  </div>
</template>
