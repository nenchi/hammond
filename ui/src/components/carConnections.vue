<script>
import axios from 'axios'

// Car maker logins (BMW CarData, VW Group EU Data Act, My Renault, MyToyota, FordConnect): hammond reads fuel level and odometer itself, no Home Assistant.
export default {
  props: {
    vehicles: { type: Array, required: true },
  },
  data() {
    return {
      accounts: [],
      bmw: { clientId: '' },
      bmwLogin: null,
      vw: {
        brand: 'volkswagen',
        email: '',
        password: '',
        pollMinutes: 15,
        minIncrease: 10,
      },
      renault: { email: '', password: '', country: 'DE', pollMinutes: 15, minIncrease: 10 },
      toyota: { brand: 'toyota', email: '', password: '', pollMinutes: 15, minIncrease: 10 },
      ford: { clientId: '', clientSecret: '', redirectUrl: window.location.origin + '/settings' },
      fordStarted: false,
      fordReturned: '',
      renaultCode: '',
      renaultCodeTo: '', // obfuscated e-mail the code went to; set = waiting for the code
      connecting: false,
      busy: '',
      timer: null,
    }
  },
  mounted() {
    this.load()
    if (!this.vehicles.length) this.$store.dispatch('vehicles/fetchVehicles')
    // back from Ford's login (redirect URL = this page): finish it with the address
    const q = this.$route.query
    if (q.code && q.state) {
      this.fordReturned = window.location.href
      this.$router.replace({ query: {} })
      this.finishFord()
    }
  },
  beforeDestroy() {
    clearTimeout(this.timer)
  },
  methods: {
    errorText(ex) {
      return (ex.response && ex.response.data && (ex.response.data.error || JSON.stringify(ex.response.data.errors))) || ex.message
    },
    toast(message, ok = true) {
      this.$buefy.toast.open(
        ok
          ? { message, type: 'is-success', duration: 3000 }
          : {
              message,
              duration: 6000,
              position: 'is-bottom',
              type: 'is-danger',
            }
      )
    },
    load() {
      return axios.get('/api/me/cars').then(
        ({ data }) =>
          (this.accounts = data.map((a) => ({
            ...a,
            links: Object.fromEntries((a.vins || []).map((vin) => [vin, (a.links || {})[vin] || ''])),
          })))
      )
    },
    startBmw() {
      axios
        .post('/api/me/cars/bmw/login', this.bmw)
        .then(({ data }) => {
          this.bmwLogin = data
          this.pollBmw()
        })
        .catch((ex) => this.toast(this.errorText(ex), false))
    },
    // the login finishes on BMW's page: ask hammond every 5 s until it has the tokens
    pollBmw() {
      this.timer = setTimeout(() => {
        axios.get('/api/me/cars/bmw/login').then(({ data }) => {
          this.bmwLogin = data
          if (data.status === 'waiting') return this.pollBmw()
          if (data.status === 'done') {
            this.toast('BMW connected: link your cars below')
            this.bmwLogin = null
            this.load()
          }
        })
      }, 5000)
    },
    // VW and Toyota: one login call that lists the cars
    connect(kind) {
      this.connecting = true
      axios
        .post(`/api/me/cars/${kind}`, this[kind])
        .then(() => {
          this[kind].password = ''
          this.toast('Connected: link your cars below')
          return this.load()
        })
        .catch((ex) => this.toast(this.errorText(ex), false))
        .finally(() => (this.connecting = false))
    },
    // Renault may send a code by e-mail first (two-factor); then the same form asks for it
    connectRenault() {
      this.connecting = true
      const req = this.renaultCodeTo
        ? axios.post('/api/me/cars/renault/code', { code: this.renaultCode })
        : axios.post('/api/me/cars/renault', this.renault)
      req
        .then(({ data }) => {
          if (data.status === 'code') {
            this.renaultCodeTo = data.email || 'your e-mail'
            return
          }
          this.renault.password = ''
          this.renaultCode = ''
          this.renaultCodeTo = ''
          this.toast('Connected: link your cars below')
          return this.load()
        })
        .catch((ex) => this.toast(this.errorText(ex), false))
        .finally(() => (this.connecting = false))
    },
    startFord() {
      axios
        .post('/api/me/cars/ford/login', this.ford)
        .then(({ data }) => {
          this.fordStarted = true
          window.open(data.url, '_blank', 'noopener')
        })
        .catch((ex) => this.toast(this.errorText(ex), false))
    },
    finishFord() {
      this.connecting = true
      axios
        .post('/api/me/cars/ford/code', { url: this.fordReturned })
        .then(() => {
          this.fordStarted = false
          this.fordReturned = ''
          this.ford.clientSecret = ''
          this.toast('Ford connected: link your car below')
          return this.load()
        })
        .catch((ex) => this.toast(this.errorText(ex), false))
        .finally(() => (this.connecting = false))
    },
    save(a) {
      axios
        .put(`/api/me/cars/${a.id}`, {
          links: a.links,
          pollMinutes: a.pollMinutes,
          minIncrease: a.minIncrease,
        })
        .then(() => this.toast('Saved'))
        .catch((ex) => this.toast(this.errorText(ex), false))
    },
    refresh(a) {
      this.busy = a.id
      axios
        .post(`/api/me/cars/${a.id}/refresh`)
        .then(() => this.toast(a.provider === 'bmw' ? 'Stream connected' : 'Newest data read'))
        .catch((ex) => this.toast(this.errorText(ex), false))
        .finally(() => {
          this.busy = ''
          this.load()
        })
    },
    remove(a) {
      this.$buefy.dialog.confirm({
        message: `Remove the ${this.title(a)} connection? Your fill-ups stay.`,
        type: 'is-danger',
        onConfirm: () => axios.delete(`/api/me/cars/${a.id}`).then(() => this.load()),
      })
    },
    title(a) {
      if (a.provider === 'renault') return 'Renault / Dacia'
      if (a.provider === 'ford') return 'Ford'
      if (a.provider === 'toyota') return a.brand === 'lexus' ? 'Lexus' : 'Toyota'
      return a.provider === 'bmw'
        ? 'BMW / MINI'
        : {
            volkswagen: 'Volkswagen',
            audi: 'Audi',
            skoda: 'Škoda',
            seat: 'SEAT',
            cupra: 'CUPRA',
          }[a.brand] || a.brand
    },
    ago(t) {
      if (!t) return 'no data yet'
      const min = Math.max(0, Math.round((Date.now() - new Date(t)) / 60000))
      return 'last data ' + (min < 60 ? `${min} min` : min < 2880 ? `${Math.round(min / 60)} h` : `${Math.round(min / 1440)} days`) + ' ago'
    },
  },
}
</script>

<template>
  <div class="box car-connections">
    <h1 class="subtitle">Car connections</h1>
    <p class="mb-3">
      hammond reads the fuel (or battery) level and odometer straight from the car maker, no Home Assistant needed. A jump in the level
      becomes a detected fill-up (bell icon, and a notification on your channels), and a new fill-up gets the car's odometer. Read-only.
      Experimental: tell us if it works with your car.
    </p>

    <div v-for="a in accounts" :key="a.id" class="box car-account">
      <p class="mb-2">
        <strong>{{ title(a) }}</strong> · {{ a.login }} ·
        <span class="has-text-grey">{{ ago(a.lastDataAt) }}</span>
      </p>
      <b-notification v-if="a.lastError" type="is-danger" :closable="false" class="car-error">{{ a.lastError }}</b-notification>
      <b-notification v-if="a.provider === 'vw'" type="is-warning" :closable="false" class="vw-delay"
        >The EU Data Act portal is not live: a new dataset comes every 15 minutes at best, often hours later while the car is parked and
        asleep. A fill-up can show up late, and the odometer can be behind.</b-notification
      >
      <b-field v-for="vin in a.vins" :key="vin" :label="vin" horizontal>
        <b-select v-model="a.links[vin]" placeholder="— not linked —" expanded>
          <option value="">— not linked —</option>
          <option v-for="v in vehicles" :key="v.id" :value="v.id">
            {{ v.nickname }}
          </option>
        </b-select>
      </b-field>
      <p v-if="!a.vins || !a.vins.length" class="help mb-2">
        No cars on this account yet (BMW: they appear with the first stream message).
      </p>
      <b-field grouped group-multiline>
        <b-field v-if="a.provider !== 'bmw'" label="Download every (minutes)" message="15 or more">
          <b-input v-model.number="a.pollMinutes" type="number" min="15" max="1440"></b-input>
        </b-field>
        <b-field label="Fill-up = level rises by at least (%)">
          <b-input v-model.number="a.minIncrease" type="number" min="2" max="50"></b-input>
        </b-field>
      </b-field>
      <div class="buttons">
        <b-button type="is-primary" class="save-car" @click="save(a)">Save</b-button>
        <b-button :loading="busy === a.id" @click="refresh(a)">{{ a.provider === 'bmw' ? 'Reconnect' : 'Fetch now' }}</b-button>
        <b-button type="is-danger" outlined @click="remove(a)">Remove</b-button>
      </div>
    </div>

    <form class="box" @submit.prevent="startBmw">
      <h2 class="has-text-weight-semibold mb-2">Add BMW / MINI (CarData)</h2>
      <p class="help mb-2">
        Once in the My BMW portal (Vehicle → BMW CarData): "Create CarData client", copy the client ID, turn on CarData API and CarData
        Stream, and under "Configure data stream" pick at least fuel level, mileage (and battery for electric cars). Live values. Only one
        app can hold your stream at a time.
      </p>
      <b-field label="Client ID">
        <b-input v-model.trim="bmw.clientId" required autocomplete="off"></b-input>
      </b-field>
      <b-button native-type="submit" type="is-primary" :disabled="!!bmwLogin && bmwLogin.status === 'waiting'">Log in to BMW</b-button>
      <b-notification v-if="bmwLogin && bmwLogin.status === 'waiting'" :closable="false" class="bmw-code mt-2"
        >Open <a :href="bmwLogin.verificationUrl" target="_blank" rel="noopener">{{ bmwLogin.verificationUrl }}</a
        >, log in and enter the code <strong>{{ bmwLogin.userCode }}</strong
        >. Waiting…</b-notification
      >
      <b-notification v-if="bmwLogin && bmwLogin.status === 'error'" type="is-danger" :closable="false" class="mt-2">{{
        bmwLogin.error
      }}</b-notification>
    </form>

    <form class="box" @submit.prevent="connect('vw')">
      <h2 class="has-text-weight-semibold mb-2">Add Volkswagen, Audi, Škoda, SEAT, CUPRA (EU Data Act)</h2>
      <p class="help mb-2">
        First on
        <a href="https://eu-data-act.vwgroup-datahub.com/" target="_blank" rel="noopener">the EU Data Act portal</a>: log in with your brand
        ID, connect the car, then "Get customised data" → continuous request, every 15 minutes, "All Data". The first dataset can take a few
        hours. hammond logs in with the same e-mail and password (saved here, never shown again).
      </p>
      <b-field grouped group-multiline>
        <b-field label="Brand">
          <b-select v-model="vw.brand">
            <option value="volkswagen">Volkswagen</option>
            <option value="audi">Audi</option>
            <option value="skoda">Škoda</option>
            <option value="seat">SEAT</option>
            <option value="cupra">CUPRA</option>
          </b-select>
        </b-field>
        <b-field label="E-mail" expanded><b-input v-model.trim="vw.email" type="email" required autocomplete="off"></b-input></b-field>
        <b-field label="Password" expanded
          ><b-input v-model="vw.password" type="password" password-reveal required autocomplete="new-password"></b-input
        ></b-field>
      </b-field>
      <b-button native-type="submit" type="is-primary" :loading="connecting">Connect</b-button>
    </form>
    <form class="box renault" @submit.prevent="connectRenault">
      <h2 class="has-text-weight-semibold mb-2">Add Renault / Dacia (My Renault)</h2>
      <p class="help mb-2">
        The login of the My Renault (or My Dacia) app. Renault may e-mail you a code first. hammond keeps only Renault's login token, not
        your password; it reads odometer and fuel every 15 minutes or more (fuel needs the tank size in Edit vehicle; electric cars:
        battery). Unofficial: Renault can change it any time. EU accounts only.
      </p>
      <template v-if="!renaultCodeTo">
        <b-field grouped group-multiline>
          <b-field label="Country" message="e.g. DE">
            <b-input v-model.trim="renault.country" maxlength="2" style="width: 6rem" required></b-input>
          </b-field>
          <b-field label="E-mail" expanded
            ><b-input v-model.trim="renault.email" type="email" required autocomplete="off"></b-input
          ></b-field>
          <b-field label="Password" expanded
            ><b-input v-model="renault.password" type="password" password-reveal required autocomplete="new-password"></b-input
          ></b-field>
        </b-field>
      </template>
      <b-field v-else :label="`Code sent to ${renaultCodeTo}`" class="renault-code">
        <b-input v-model.trim="renaultCode" required autocomplete="one-time-code" inputmode="numeric"></b-input>
      </b-field>
      <div class="buttons">
        <b-button native-type="submit" type="is-primary" :loading="connecting">{{ renaultCodeTo ? 'Confirm code' : 'Connect' }}</b-button>
        <b-button v-if="renaultCodeTo" @click="renaultCodeTo = ''">Cancel</b-button>
      </div>
    </form>
    <form class="box toyota" @submit.prevent="connect('toyota')">
      <h2 class="has-text-weight-semibold mb-2">Add Toyota / Lexus (MyToyota, Europe)</h2>
      <p class="help mb-2">
        The login of the MyToyota (or Lexus Link+) app. hammond reads odometer and fuel or battery level every 15 minutes or more, as the
        car last reported them. The password is saved here (never shown again): Toyota's login runs out and hammond logs in again by itself.
        Unofficial: Toyota can change it any time.
      </p>
      <b-field grouped group-multiline>
        <b-field label="Brand">
          <b-select v-model="toyota.brand">
            <option value="toyota">Toyota</option>
            <option value="lexus">Lexus</option>
          </b-select>
        </b-field>
        <b-field label="E-mail" expanded><b-input v-model.trim="toyota.email" type="email" required autocomplete="off"></b-input></b-field>
        <b-field label="Password" expanded
          ><b-input v-model="toyota.password" type="password" password-reveal required autocomplete="new-password"></b-input
        ></b-field>
      </b-field>
      <b-button native-type="submit" type="is-primary" :loading="connecting">Connect</b-button>
    </form>
    <form class="box ford" @submit.prevent="startFord">
      <h2 class="has-text-weight-semibold mb-2">Add Ford (FordConnect, official)</h2>
      <p class="help mb-2">
        Once: on <a href="https://developer.ford.com/" target="_blank" rel="noopener">developer.ford.com</a> (free account) register an
        application in the EU, UK or NA portal, with the redirect URL below as "Authorization Code" redirect. Ford checks that it can reach
        that address: if your hammond isn't on the internet, use any https page you have and paste the address you land on after the login.
        One login per car; Ford asks for a new login once a year. Odometer and fuel or battery level every 15 minutes or more.
      </p>
      <b-field grouped group-multiline>
        <b-field label="Client ID" expanded><b-input v-model.trim="ford.clientId" required autocomplete="off"></b-input></b-field>
        <b-field label="Client secret" expanded
          ><b-input v-model="ford.clientSecret" type="password" password-reveal required autocomplete="new-password"></b-input
        ></b-field>
      </b-field>
      <b-field label="Redirect URL (as registered at Ford)">
        <b-input v-model.trim="ford.redirectUrl" type="url" required></b-input>
      </b-field>
      <b-button native-type="submit" type="is-primary">Log in at Ford</b-button>
      <template v-if="fordStarted">
        <b-field label="After the login: the address your browser shows (only needed if it isn't this hammond page)" class="mt-3">
          <b-input v-model.trim="fordReturned" placeholder="https://…?code=…&state=…"></b-input>
        </b-field>
        <b-button :loading="connecting" :disabled="!fordReturned" @click="finishFord">Finish</b-button>
      </template>
    </form>
  </div>
</template>
