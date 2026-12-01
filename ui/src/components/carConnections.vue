<script>
import axios from 'axios'

// Car maker logins (BMW CarData, VW Group EU Data Act): hammond reads fuel level and odometer itself, no Home Assistant.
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
      connecting: false,
      busy: '',
      timer: null,
    }
  },
  mounted() {
    this.load()
    if (!this.vehicles.length) this.$store.dispatch('vehicles/fetchVehicles')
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
    connectVw() {
      this.connecting = true
      axios
        .post('/api/me/cars/vw', this.vw)
        .then(() => {
          this.vw.password = ''
          this.toast('Connected: link your cars below')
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
        .then(() => this.toast(a.provider === 'vw' ? 'Newest dataset read' : 'Stream connected'))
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
        <b-field v-if="a.provider === 'vw'" label="Download every (minutes)" message="15 or more">
          <b-input v-model.number="a.pollMinutes" type="number" min="15" max="1440"></b-input>
        </b-field>
        <b-field label="Fill-up = level rises by at least (%)">
          <b-input v-model.number="a.minIncrease" type="number" min="2" max="50"></b-input>
        </b-field>
      </b-field>
      <div class="buttons">
        <b-button type="is-primary" class="save-car" @click="save(a)">Save</b-button>
        <b-button :loading="busy === a.id" @click="refresh(a)">{{ a.provider === 'vw' ? 'Fetch now' : 'Reconnect' }}</b-button>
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

    <form class="box" @submit.prevent="connectVw">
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
  </div>
</template>
