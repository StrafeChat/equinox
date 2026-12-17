// Two-instance federation privacy test (run by run.sh; see .github/workflows/federation-e2e.yml).
//
// alice owns a Space on a.test (A). bob and dan, accounts on b.test (B), join it with an
// invite `code@a.test`, so B keeps a mirror. Through the real REST API and gateway on both
// instances, plus a recording proxy in front of each instance's federation endpoint, it
// checks the rule in AGENTS.md "A federated space's private rooms stay private across
// instances":
//   1. joining by `code@domain` works and B mirrors the Space;
//   2. messages, edits, reactions, pins, typing and voice states in a Room bob can view
//      reach B and bob's gateway;
//   3. in a Room nobody on B can view (role override, private Section, private thread,
//      private voice room) A relays nothing to B - no request carries the content or names
//      the Room on a content path, B's tables hold none of it and no gateway on B delivers it;
//      in a Room only dan (on B) can view, B gets the content and gives it to dan only;
//   4. granting View later makes new content flow, revoking stops it again, and a message
//      delete still reaches every peer that may hold a copy;
//   5. an end-to-end encrypted Room relays only ciphertext in both directions.
//
// Accounts and data are throwaway; the instances run on fresh keyspaces.
import fs from 'node:fs'
import { execFileSync } from 'node:child_process'

const A = { name: 'A', domain: 'a.test', api: 'http://127.0.0.1:4800', gw: 'ws://127.0.0.1:4801/events' }
const B = { name: 'B', domain: 'b.test', api: 'http://127.0.0.1:4810', gw: 'ws://127.0.0.1:4811/events' }
const WORK = process.env.FED_E2E_WORK || '.'
const CQLSH = (process.env.FED_E2E_CQLSH || '').trim().split(/\s+/).filter(Boolean)
const KS_B = process.env.FED_E2E_KEYSPACE_B || 'fede2e_b'
const KS_A = process.env.FED_E2E_KEYSPACE_A || 'fede2e_a'
const PW = 'Fed-e2e-Passw0rd!'
const SUF = String(Date.now() % 1e8)
const VIEW = 1n // PermViewRoom = 1 << 0
const sleep = ms => new Promise(r => setTimeout(r, ms))

let pass = 0, fail = 0
const failures = []
function ok(cond, what, extra) {
  if (cond) pass++
  else { fail++; failures.push(what) }
  console.log(`${cond ? 'PASS' : 'FAIL'}  ${what}${!cond && extra !== undefined ? '  ' + JSON.stringify(extra).slice(0, 1500) : ''}`)
}
const section = t => console.log(`\n== ${t}`)

// Snowflakes are past 2^53: keep every long integer as a string when parsing.
const parse = text => JSON.parse(text.replace(/([:\[,]\s*)(-?\d{16,})(?=\s*[,\]}])/g, '$1"$2"'))
function tryParse(text) { try { return parse(text) } catch { return text } }

async function req(inst, tok, method, path, body) {
  const r = await fetch(inst.api + path, {
    method,
    headers: { 'Content-Type': 'application/json', ...(tok ? { Authorization: 'Bearer ' + tok } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  const text = await r.text()
  return { status: r.status, json: tryParse(text), text }
}
async function must(inst, tok, method, path, body, what) {
  const r = await req(inst, tok, method, path, body)
  if (r.status >= 300) throw new Error(`${what || method + ' ' + path} on ${inst.name}: ${r.status} ${r.text.slice(0, 400)}`)
  return r.json
}

async function account(inst, name) {
  const email = `${name}@example.com`
  const reg = await req(inst, null, 'POST', '/auth/register', { email, username: name, password: PW, date_of_birth: '2000-01-01T00:00:00Z' })
  if (reg.status >= 300) console.log(`      register ${name} on ${inst.name}: ${reg.status} ${reg.text.slice(0, 200)}`)
  for (let i = 0; i < 10; i++) {
    const r = await req(inst, null, 'POST', '/auth/login', { email, password: PW })
    if (r.json?.token) {
      const me = await must(inst, r.json.token, 'GET', '/users/@me')
      return { inst, name, tok: r.json.token, id: String(me.id) }
    }
    await sleep(1500)
  }
  throw new Error(`login failed for ${name} on ${inst.name}`)
}

// ---- gateway -----------------------------------------------------------------------------
function gateway(inst, user) {
  const ws = new WebSocket(`${inst.gw}?token=${encodeURIComponent(user.tok)}`)
  const g = { ws, user, frames: [], events: [], subscribed: new Set() }
  g.ready = new Promise((resolve, reject) => {
    ws.onmessage = m => {
      const raw = typeof m.data === 'string' ? m.data : Buffer.from(m.data).toString('utf8')
      let p
      try { p = parse(raw) } catch { return }
      if (p.op === 4) resolve(p.d)
      else if (p.op === 3) { g.frames.push(raw); g.events.push({ at: Date.now(), raw, t: p.d?.t || p.d?.type, d: p.d?.d ?? p.d?.data ?? p.d }) }
    }
    ws.onerror = e => reject(new Error('gateway error ' + (e.message || '')))
    setTimeout(() => reject(new Error(`no READY from ${inst.name} for ${user.name}`)), 20000)
  })
  const hb = setInterval(() => { try { ws.send(JSON.stringify({ op: 0 })) } catch {} }, 15000)
  g.subscribe = id => { id = String(id); if (!g.subscribed.has(id)) { g.subscribed.add(id); ws.send(JSON.stringify({ op: 1, d: { space_id: id } })) } }
  g.close = () => { clearInterval(hb); try { ws.close() } catch {} }
  g.since = t => g.events.filter(e => e.at >= t)
  return g
}
async function connect(inst, user, spaceId) {
  const g = gateway(inst, user)
  const ready = await g.ready
  g.readyData = ready
  g.subscribe(spaceId)
  for (const r of ready.space_rooms?.[spaceId] || []) g.subscribe(r.id)
  await sleep(300)
  return g
}
const readyRoomNames = (ready, spaceId) => (ready.space_rooms?.[spaceId] || []).map(r => r.name)
async function waitFor(fn, ms = 12000) {
  const end = Date.now() + ms
  for (;;) {
    const v = fn()
    if (v) return v
    if (Date.now() > end) return null
    await sleep(250)
  }
}

// ---- proxy captures ----------------------------------------------------------------------
// proxy-b.jsonl: requests that arrive at B (sent by A) and B's answers.
// proxy-a.jsonl: requests that arrive at A (sent by B) and A's answers.
function capture(which) {
  const file = `${WORK}/proxy-${which}.jsonl`
  if (!fs.existsSync(file)) return []
  return fs.readFileSync(file, 'utf8').split('\n').filter(Boolean).map(l => JSON.parse(l))
    .map(e => ({ ...e, t: Date.parse(e.at), fpath: e.path.replace(/^\/federation\/v1/, '').replace(/\?.*$/, '') }))
}
const intoB = (since = 0) => capture('b').filter(e => e.from === A.domain && e.t >= since)   // A -> B requests
const fromA = (since = 0) => capture('a').filter(e => e.from === B.domain && e.t >= since)   // B -> A requests, A's answers
// Paths that carry a Room's content or activity. A Room's structure (it exists, its
// overrides) is relayed to every mirror on purpose: the mirror judges visibility itself.
const CONTENT_PATHS = new Set(['/rooms/messages', '/rooms/reactions', '/rooms/reactions/delete', '/rooms/pins',
  '/rooms/typing', '/rooms/voice/state', '/rooms/voice/call', '/spaces/messages'])
const DELETE_PATH = '/rooms/messages/delete'

// ---- B's tables --------------------------------------------------------------------------
function cql(ks, query) {
  if (!CQLSH.length) return null
  return execFileSync(CQLSH[0], [...CQLSH.slice(1), '-k', ks, '-e', query], { encoding: 'utf8', maxBuffer: 64 << 20 })
}
function bLocalRoom(originRoomId) {
  const out = cql(KS_B, `SELECT room_id FROM federated_rooms_by_origin WHERE origin_domain = '${A.domain}' AND origin_room_id = ${originRoomId}`)
  const m = out && out.match(/^\s*(-?\d{5,})\s*$/m)
  return m ? m[1] : null
}

// ---- setup -------------------------------------------------------------------------------
const perm = n => String(n)
async function room(owner, spaceId, body) { return must(A, owner.tok, 'POST', `/spaces/${spaceId}/rooms`, body, `create room ${body.name}`) }
async function deny(owner, spaceId, roomId, roleId) {
  await must(A, owner.tok, 'PUT', `/spaces/${spaceId}/rooms/${roomId}/overrides/${roleId}`, { allow: '0', deny: perm(VIEW) }, 'deny View')
}
async function allow(owner, spaceId, roomId, roleId) {
  await must(A, owner.tok, 'PUT', `/spaces/${spaceId}/rooms/${roomId}/overrides/${roleId}`, { allow: perm(VIEW | (1n << 1n) | (1n << 2n)), deny: '0' }, 'allow View')
}
let lastSend = 0
async function send(user, roomId, body) {
  const gap = 800 - (Date.now() - lastSend) // stay under the 15 per 10 s message limiter
  if (gap > 0) await sleep(gap)
  lastSend = Date.now()
  const m = await must(user.inst, user.tok, 'POST', `/rooms/${roomId}/messages`, body, 'send message')
  return String(m.id)
}
const THUMBS = encodeURIComponent('👍')

let alice, bob, dan
const gws = []
try {
  section('1. accounts, Space on A, join from B with code@a.test')
  alice = await account(A, 'alice' + SUF)
  bob = await account(B, 'bob' + SUF)
  dan = await account(B, 'dan' + SUF)
  const space = await must(A, alice.tok, 'POST', '/spaces', { name: 'Fed privacy ' + SUF })
  const SP = String(space.id)
  const everyone = String(space.everyone_role_id || (await must(A, alice.tok, 'GET', `/spaces/${SP}`)).everyone_role_id)
  const mods = await must(A, alice.tok, 'POST', `/spaces/${SP}/roles`, { name: 'Mods', permissions: '0' })
  const insiders = await must(A, alice.tok, 'POST', `/spaces/${SP}/roles`, { name: 'Insiders', permissions: '0' })

  const R = {}
  R.open = await room(alice, SP, { name: 'open', type: 3 })
  R.vault = await room(alice, SP, { name: 'vault', type: 3, e2ee_enabled: true })
  R.lounge = await room(alice, SP, { name: 'lounge', type: 4 })
  R.secret = await room(alice, SP, { name: 'secret', type: 3 })
  await deny(alice, SP, R.secret.id, everyone)
  R.staff = await room(alice, SP, { name: 'Staff', type: 5 })
  await deny(alice, SP, R.staff.id, everyone)
  R.staffChat = await room(alice, SP, { name: 'staff-chat', type: 3, parent_id: String(R.staff.id) })
  R.mods = await room(alice, SP, { name: 'mods', type: 3 })
  await deny(alice, SP, R.mods.id, everyone)
  await allow(alice, SP, R.mods.id, String(mods.id))
  R.gated = await room(alice, SP, { name: 'gated', type: 3 })
  await deny(alice, SP, R.gated.id, everyone)
  await allow(alice, SP, R.gated.id, String(insiders.id))
  R.backstage = await room(alice, SP, { name: 'backstage', type: 4 })
  await deny(alice, SP, R.backstage.id, everyone)
  for (const k of Object.keys(R)) R[k].id = String(R[k].id)
  const staffChatOnA = (await must(A, alice.tok, 'GET', `/spaces/${SP}/rooms`)).find(r => String(r.id) === R.staffChat.id)
  console.log(`      space ${SP}; staff-chat parent=${staffChatOnA?.parent_id} synced=${staffChatOnA?.permissions_synced}`)

  const invite = await must(A, alice.tok, 'POST', `/spaces/${SP}/invites`, {})
  const code = `${invite.code}@${A.domain}`
  const bj = await req(B, bob.tok, 'POST', `/spaces/invites/${encodeURIComponent(code)}/join`)
  ok(bj.status === 200 || bj.status === 201, `bob joins from B with ${code.replace(invite.code, '<code>')}`, [bj.status, bj.text.slice(0, 300)])
  const BSP = String(bj.json?.id || bj.json?.space?.id)
  const dj = await req(B, dan.tok, 'POST', `/spaces/invites/${encodeURIComponent(code)}/join`)
  ok(dj.status === 200 || dj.status === 201, 'dan joins from B', [dj.status, dj.text.slice(0, 300)])
  ok(BSP && BSP !== SP, 'B keeps its own mirror of the Space (a local id)', { A: SP, B: BSP })
  const bSpace = await req(B, bob.tok, 'GET', `/spaces/${BSP}`)
  ok(bSpace.status === 200 && JSON.stringify(bSpace.json).includes(A.domain), 'B says the Space is hosted on a.test', bSpace.status)

  const membersA = await must(A, alice.tok, 'GET', `/spaces/${SP}/members?limit=100`)
  const memberList = Array.isArray(membersA) ? membersA : membersA.members || []
  const onA = prefix => memberList.find(m => (m.username || m.user?.username || '').startsWith(prefix))
  const bobOnA = onA('bob' + SUF), danOnA = onA('dan' + SUF)
  ok(!!bobOnA && !!danOnA, 'A lists bob and dan as members of its Space', memberList.map(m => m.username || m.user?.username))
  const memberId = m => String(m.id ?? m.user_id ?? m.user?.id)
  await must(A, alice.tok, 'PUT', `/spaces/${SP}/members/${memberId(danOnA)}/roles/${mods.id}`, undefined, 'give dan Mods')
  await sleep(2500)

  section('2. what B shows bob and dan')
  const gBob = await connect(B, bob, BSP); gws.push(gBob)
  const gDan = await connect(B, dan, BSP); gws.push(gDan)
  const bobRooms = readyRoomNames(gBob.readyData, BSP), danRooms = readyRoomNames(gDan.readyData, BSP)
  const hiddenFromBob = ['secret', 'Staff', 'staff-chat', 'mods', 'gated', 'backstage']
  ok(['open', 'vault', 'lounge'].every(n => bobRooms.includes(n)), 'bob\'s READY on B lists the open Rooms', bobRooms)
  for (const n of hiddenFromBob) ok(!bobRooms.includes(n), `bob's READY on B hides ${n}`, bobRooms)
  ok(danRooms.includes('mods'), 'dan\'s READY on B lists mods (he has Mods on A)', danRooms)
  for (const n of ['secret', 'Staff', 'staff-chat', 'gated', 'backstage']) ok(!danRooms.includes(n), `dan's READY on B hides ${n}`, danRooms)
  const bobRest = await must(B, bob.tok, 'GET', `/spaces/${BSP}/rooms`)
  const restNames = bobRest.map(r => r.name)
  for (const n of hiddenFromBob) ok(!restNames.includes(n), `GET /spaces/:id/rooms on B hides ${n} from bob`, restNames)
  const bRoom = name => String((bobRest.find(r => r.name === name) || {}).id)
  const BR = { open: bRoom('open'), vault: bRoom('vault'), lounge: bRoom('lounge') }
  BR.mods = String((gDan.readyData.space_rooms?.[BSP] || []).find(r => r.name === 'mods')?.id)
  const vaultOnB = bobRest.find(r => r.name === 'vault')
  ok(vaultOnB?.e2ee_enabled === true, 'B knows vault is end-to-end encrypted', vaultOnB)

  section('3. an open Room: content reaches B and bob')
  let t0 = Date.now()
  const openMark = `OPEN-${SUF}`
  const mOpen = await send(alice, R.open.id, { plaintext: `${openMark} hello from a.test` })
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'MESSAGE_CREATE' && e.raw.includes(openMark))), 'bob gets MESSAGE_CREATE from A on B\'s gateway')
  await must(A, alice.tok, 'PATCH', `/rooms/${R.open.id}/messages/${mOpen}`, { plaintext: `${openMark} edited` })
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'MESSAGE_UPDATE' && e.raw.includes(`${openMark} edited`))), 'bob gets the edit (MESSAGE_UPDATE)')
  await must(A, alice.tok, 'PUT', `/rooms/${R.open.id}/messages/${mOpen}/reactions/${THUMBS}`)
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'MESSAGE_REACTION_ADD' && e.raw.includes(mOpen))), 'bob gets the reaction (MESSAGE_REACTION_ADD)')
  await must(A, alice.tok, 'PUT', `/rooms/${R.open.id}/messages/${mOpen}/pin`)
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'ROOM_PINS_UPDATE' && e.raw.includes(BR.open))), 'bob gets the pin (ROOM_PINS_UPDATE)')
  const bobPins = await req(B, bob.tok, 'GET', `/rooms/${BR.open}/pins`)
  ok(bobPins.status === 200 && bobPins.text.includes(mOpen), 'B lists the pinned message for bob', [bobPins.status, bobPins.text.slice(0, 200)])
  await must(A, alice.tok, 'POST', `/rooms/${R.open.id}/typing`)
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'TYPING_START' && e.raw.includes(BR.open))), 'bob sees alice typing (TYPING_START)')
  ok(intoB(t0).some(e => e.fpath === '/rooms/messages' && e.req.includes(openMark)), 'the proxy saw A relay the message to B')
  const reply = await send(bob, BR.open, { plaintext: `REPLY-${SUF} from b.test` })
  const aHist = await must(A, alice.tok, 'GET', `/rooms/${R.open.id}/messages?limit=20`)
  ok(JSON.stringify(aHist).includes(`REPLY-${SUF}`), 'bob\'s message from B lands on A', reply)
  const danOpen = gDan.events.find(e => e.t === 'MESSAGE_CREATE' && e.raw.includes(openMark))
  ok(!!danOpen, 'dan gets the open Room\'s message too')

  section('4. private Rooms: nothing about their content reaches B')
  t0 = Date.now()
  // Private targets: nobody on B can view them. mods: only dan on B can view it.
  const R6 = await must(A, alice.tok, 'POST', `/rooms/${R.open.id}/threads`, { name: 'private-thread', private: true }, 'create private thread')
  R.thread = { ...R6, id: String(R6.id) }
  const priv = {}
  for (const k of ['secret', 'staffChat', 'gated', 'thread', 'mods']) {
    const mark = `PRIV-${k}-${SUF}`
    const id = await send(alice, R[k].id, { plaintext: `${mark} for viewers only` })
    await must(A, alice.tok, 'PATCH', `/rooms/${R[k].id}/messages/${id}`, { plaintext: `${mark} edited` })
    await must(A, alice.tok, 'PUT', `/rooms/${R[k].id}/messages/${id}/reactions/${THUMBS}`)
    await must(A, alice.tok, 'PUT', `/rooms/${R[k].id}/messages/${id}/pin`)
    await must(A, alice.tok, 'POST', `/rooms/${R[k].id}/typing`)
    priv[k] = { mark, id, room: R[k].id }
  }
  await waitFor(() => gDan.events.find(e => e.t === 'MESSAGE_CREATE' && e.raw.includes(priv.mods.mark)), 10000)
  await sleep(4000) // let the outbox drain
  const noViewer = ['secret', 'staffChat', 'gated', 'thread']
  const bobSince = gBob.since(t0), danSince = gDan.since(t0)
  for (const k of noViewer) {
    const p = priv[k]
    const leakedBob = bobSince.filter(e => e.raw.includes(p.mark) || e.raw.includes(p.id))
    const leakedDan = danSince.filter(e => e.raw.includes(p.mark) || e.raw.includes(p.id))
    ok(leakedBob.length === 0 && leakedDan.length === 0, `${k}: no gateway event on B carries its message, edit, reaction or pin`, [...leakedBob, ...leakedDan].map(e => e.t))
    const relays = intoB(t0).filter(e => (CONTENT_PATHS.has(e.fpath) && e.req.includes(p.room)) || e.req.includes(p.mark) || (e.fpath !== DELETE_PATH && e.req.includes(p.id)))
    ok(relays.length === 0, `${k}: A sends B no request carrying its content, typing, reactions or pins`, relays.map(e => `${e.method} ${e.fpath}`))
    const answers = fromA(t0).filter(e => e.res?.includes(p.mark) || e.res?.includes(p.id))
    ok(answers.length === 0, `${k}: no answer A gives B mentions its messages`, answers.map(e => `${e.method} ${e.fpath}`))
  }
  // mods: B has a viewer (dan), so the content goes to B, and B gives it to dan alone.
  ok(intoB(t0).some(e => e.fpath === '/rooms/messages' && e.req.includes(priv.mods.mark)), 'mods: A relays to B, which has a member who can view it (dan)')
  ok(danSince.some(e => e.t === 'MESSAGE_CREATE' && e.raw.includes(priv.mods.mark)), 'mods: dan gets the message on B')
  ok(danSince.some(e => e.t === 'MESSAGE_REACTION_ADD' && e.raw.includes(priv.mods.id)), 'mods: dan gets the reaction on B')
  ok(danSince.some(e => e.t === 'ROOM_PINS_UPDATE' && e.raw.includes(BR.mods)), 'mods: dan gets the pin on B')
  ok(danSince.some(e => e.t === 'TYPING_START' && e.raw.includes(BR.mods)), 'mods: dan sees typing on B')
  const bobMods = bobSince.filter(e => e.raw.includes(priv.mods.mark) || e.raw.includes(priv.mods.id) || e.raw.includes(BR.mods))
  ok(bobMods.length === 0, 'mods: bob, on the same instance without View, gets none of it from B', bobMods.map(e => e.t))
  const bobModsHist = await req(B, bob.tok, 'GET', `/rooms/${BR.mods}/messages?limit=20`)
  ok(bobModsHist.status >= 400 && !bobModsHist.text.includes(priv.mods.mark), 'mods: B refuses bob the history', [bobModsHist.status, bobModsHist.text.slice(0, 200)])
  const bobModsPins = await req(B, bob.tok, 'GET', `/rooms/${BR.mods}/pins`)
  ok(bobModsPins.status >= 400 && !bobModsPins.text.includes(priv.mods.id), 'mods: B refuses bob the pins', [bobModsPins.status, bobModsPins.text.slice(0, 200)])
  // bob cannot subscribe himself to it either.
  const before = gBob.events.length
  gBob.subscribe(BR.mods)
  await sleep(300)
  await send(alice, R.mods.id, { plaintext: `PRIV-mods2-${SUF}` })
  await waitFor(() => gDan.events.find(e => e.raw.includes(`PRIV-mods2-${SUF}`)), 8000)
  await sleep(1000)
  ok(!gBob.events.slice(before).some(e => e.raw.includes(`PRIV-mods2-${SUF}`)), 'mods: bob subscribing to its id on B\'s gateway still receives nothing')

  if (CQLSH.length) {
    const dump = cql(KS_B, 'SELECT room_id, id, plaintext, ciphertext FROM messages')
    const pins = cql(KS_B, 'SELECT room_id, message_id FROM room_pins')
    const reactions = cql(KS_B, 'SELECT room_id, message_id, emoji FROM message_reactions')
    for (const k of noViewer) {
      const p = priv[k]
      ok(!dump.includes(p.mark) && !dump.includes(p.id), `${k}: B's messages table holds nothing of it`)
      ok(!pins.includes(p.id) && !reactions.includes(p.id), `${k}: B's pins and reactions tables hold nothing of it`)
      const local = bLocalRoom(p.room)
      if (local) ok(!new RegExp(`^\\s*${local}\\s*\\|`, 'm').test(dump), `${k}: B's copy of the Room (${local}) has no messages`)
    }
    ok(dump.includes(priv.mods.mark), 'mods: B stored the message for dan (positive control for the table check)')
  } else {
    console.log('      (FED_E2E_CQLSH unset: skipping the checks on B\'s tables)')
  }

  section('5. voice: a private voice Room\'s occupancy stays on A')
  if (process.env.LIVEKIT_URL) {
    t0 = Date.now()
    const j1 = await req(A, alice.tok, 'POST', `/rooms/${R.lounge.id}/voice/join`, {})
    ok(j1.status === 200, 'alice joins lounge on A', [j1.status, j1.text.slice(0, 200)])
    ok(!!await waitFor(() => gBob.events.find(e => e.t === 'VOICE_STATE_UPDATE' && e.raw.includes(BR.lounge) && e.raw.includes('alice' + SUF))), 'bob sees alice in lounge (VOICE_STATE_UPDATE)')
    const bStates = await req(B, bob.tok, 'GET', `/rooms/${BR.lounge}/voice/states`)
    ok(bStates.text.includes('alice' + SUF), 'B lists alice in lounge', bStates.text.slice(0, 200))
    const t1 = Date.now()
    const j2 = await req(A, alice.tok, 'POST', `/rooms/${R.backstage.id}/voice/join`, {})
    ok(j2.status === 200, 'alice moves to backstage (private) on A', [j2.status, j2.text.slice(0, 200)])
    // B's reconciler asks A who is in the voice Rooms it mirrors; wait for at least one ask.
    await waitFor(() => fromA(t1).some(e => e.fpath === '/rooms/voice/states'), 40000)
    await sleep(3000)
    const vsBob = gBob.since(t1).filter(e => e.t === 'VOICE_STATE_UPDATE')
    ok(vsBob.every(e => e.raw.includes(BR.lounge) && /"left"\s*:\s*true/.test(e.raw)), 'bob only sees alice leave lounge, never where she went', vsBob.map(e => e.raw.slice(0, 300)))
    ok(!gDan.since(t1).some(e => e.t === 'VOICE_STATE_UPDATE' && !/"left"\s*:\s*true/.test(e.raw)), 'dan sees no voice state for backstage either')
    const vRelays = intoB(t1).filter(e => e.fpath.startsWith('/rooms/voice/') && e.req.includes(R.backstage.id))
    ok(vRelays.length === 0, 'A sends B no voice state naming backstage', vRelays.map(e => e.req.slice(0, 300)))
    const pulls = fromA(t0).filter(e => e.fpath === '/rooms/voice/states')
    const leakyPull = pulls.filter(e => {
      const r = tryParse(e.res || '')
      return (r?.rooms || []).some(x => String(x.room?.origin_room_id) === R.backstage.id && (x.states || []).length > 0)
    })
    console.log(`      B asked A for voice states ${pulls.length} time(s)`)
    ok(leakyPull.length === 0, 'A\'s answers to B\'s voice-state pulls never list who is in backstage', leakyPull.map(e => e.res.slice(0, 300)))
    const bStates2 = await req(B, bob.tok, 'GET', `/rooms/${BR.lounge}/voice/states`)
    ok(!bStates2.text.includes('alice' + SUF), 'B no longer lists alice in lounge', bStates2.text.slice(0, 200))
    await req(A, alice.tok, 'POST', '/voice/leave')
  } else {
    console.log('      (LIVEKIT_URL unset: skipping voice)')
  }

  section('6. grant View later, then revoke it')
  const bobId = memberId(bobOnA)
  t0 = Date.now()
  await must(A, alice.tok, 'PUT', `/spaces/${SP}/members/${bobId}/roles/${insiders.id}`, undefined, 'give bob Insiders')
  const created = await waitFor(() => gBob.since(t0).find(e => e.t === 'SPACE_ROOM_CREATE' && e.raw.includes('"gated"')))
  ok(!!created, 'bob\'s gateway on B announces gated once he can view it')
  const bobRest2 = await must(B, bob.tok, 'GET', `/spaces/${BSP}/rooms`)
  BR.gated = String((bobRest2.find(r => r.name === 'gated') || {}).id)
  ok(BR.gated !== 'undefined', 'GET /spaces/:id/rooms on B now lists gated for bob', bobRest2.map(r => r.name))
  gBob.subscribe(BR.gated)
  await sleep(500)
  const g2 = `GRANTED-${SUF}`
  const mG2 = await send(alice, R.gated.id, { plaintext: `${g2} now visible` })
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'MESSAGE_CREATE' && e.raw.includes(g2))), 'a new message in gated reaches bob')
  await must(A, alice.tok, 'PUT', `/rooms/${R.gated.id}/messages/${mG2}/reactions/${THUMBS}`)
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'MESSAGE_REACTION_ADD' && e.raw.includes(mG2))), 'and its reaction')
  const tPin = Date.now()
  await must(A, alice.tok, 'PUT', `/rooms/${R.gated.id}/messages/${mG2}/pin`)
  ok(!!await waitFor(() => gBob.since(tPin).find(e => e.t === 'ROOM_PINS_UPDATE' && e.raw.includes(BR.gated))), 'and its pin')
  await must(A, alice.tok, 'POST', `/rooms/${R.gated.id}/typing`)
  ok(!!await waitFor(() => gBob.events.find(e => e.t === 'TYPING_START' && e.raw.includes(BR.gated))), 'and typing')

  t0 = Date.now()
  await must(A, alice.tok, 'DELETE', `/spaces/${SP}/members/${bobId}/roles/${insiders.id}`, undefined, 'take Insiders from bob')
  ok(!!await waitFor(() => gBob.since(t0).find(e => e.t === 'SPACE_ROOM_DELETE' && e.raw.includes(BR.gated))), 'bob\'s gateway on B drops gated when View is revoked')
  await sleep(1500)
  const t2 = Date.now()
  const g3 = `REVOKED-${SUF}`
  const mG3 = await send(alice, R.gated.id, { plaintext: `${g3} private again` })
  await must(A, alice.tok, 'PUT', `/rooms/${R.gated.id}/messages/${mG3}/reactions/${THUMBS}`)
  await must(A, alice.tok, 'PUT', `/rooms/${R.gated.id}/messages/${mG3}/pin`)
  await must(A, alice.tok, 'PATCH', `/rooms/${R.gated.id}/messages/${mG2}`, { plaintext: `${g2} edited after revoke EDIT-${SUF}` })
  await must(A, alice.tok, 'POST', `/rooms/${R.gated.id}/typing`)
  await sleep(4000)
  const afterRevoke = gBob.since(t2).filter(e => e.raw.includes(g3) || e.raw.includes(mG3) || e.raw.includes(`EDIT-${SUF}`) || e.raw.includes(BR.gated))
  ok(afterRevoke.length === 0, 'after the revoke, nothing from gated reaches bob on B', afterRevoke.map(e => e.t))
  const revokeRelays = intoB(t2).filter(e => (CONTENT_PATHS.has(e.fpath) && e.req.includes(R.gated.id)) || e.req.includes(g3) || e.req.includes(`EDIT-${SUF}`))
  ok(revokeRelays.length === 0, 'after the revoke, A relays nothing of gated to B (message, edit, reaction, pin, typing)', revokeRelays.map(e => `${e.method} ${e.fpath}`))
  const bobGatedHist = await req(B, bob.tok, 'GET', `/rooms/${BR.gated}/messages?limit=20`)
  ok(bobGatedHist.status >= 400 && !bobGatedHist.text.includes(g3), 'B refuses bob gated\'s history after the revoke', [bobGatedHist.status, bobGatedHist.text.slice(0, 200)])

  section('7. deletes reach every peer that may hold a copy')
  const t3 = Date.now()
  await must(A, alice.tok, 'DELETE', `/rooms/${R.gated.id}/messages/${mG2}`)
  await must(A, alice.tok, 'DELETE', `/rooms/${R.secret.id}/messages/${priv.secret.id}`)
  await sleep(4000)
  const dels = intoB(t3).filter(e => e.fpath === DELETE_PATH)
  ok(dels.some(e => e.req.includes(mG2) && e.status < 300), 'the delete of a message B stored while bob could view gated is sent to B', dels.map(e => [e.status, e.req.slice(0, 200)]))
  ok(dels.every(e => !e.req.includes(g2) && !e.req.includes(priv.secret.mark)), 'deletes carry ids only, no content')
  console.log(`      delete of the never-relayed secret message sent to B: ${dels.some(e => e.req.includes(priv.secret.id))} (documented: deletes go to every peer)`)
  if (CQLSH.length) {
    const local = bLocalRoom(R.gated.id)
    const row = local ? cql(KS_B, `SELECT id, deleted_at, plaintext FROM messages WHERE room_id = ${local} AND id = ${mG2}`) : ''
    ok(!row.includes(g2), 'B no longer serves the deleted message\'s text from its copy', row)
  }

  section('8. an end-to-end encrypted Room relays only ciphertext')
  const t4 = Date.now()
  const ct = `CIPHERTEXT-${SUF}`, pt = `PLAINTEXT-LEAK-${SUF}`
  const mV = await send(alice, R.vault.id, { ciphertext: ct, plaintext: pt, sender_device_id: '1' })
  const vEv = await waitFor(() => gBob.events.find(e => e.t === 'MESSAGE_CREATE' && e.raw.includes(ct)))
  ok(!!vEv, 'bob gets the encrypted message on B')
  ok(vEv && !vEv.raw.includes(pt), 'bob\'s copy has no plaintext body', vEv?.raw.slice(0, 300))
  const ct2 = `CIPHERTEXT-B-${SUF}`, pt2 = `PLAINTEXT-B-LEAK-${SUF}`
  // A client should never send a plaintext body to an encrypted Room; the server must drop
  // one if it does (messages.Service keeps only the ciphertext). The mirror must drop it too
  // before forwarding the write to the origin, for a new message and for an edit.
  const mV2 = await send(bob, BR.vault, { ciphertext: ct2, plaintext: pt2, sender_device_id: '1' })
  const pt3 = `PLAINTEXT-B-EDIT-LEAK-${SUF}`
  await must(B, bob.tok, 'PATCH', `/rooms/${BR.vault}/messages/${mV2}`, { ciphertext: `${ct2}-edited`, plaintext: pt3 }, 'edit encrypted message from B')
  await sleep(3000)
  ok(intoB(t4).some(e => e.fpath === '/rooms/messages' && e.req.includes(ct)), 'A relays the ciphertext to B')
  const aVault = await must(A, alice.tok, 'GET', `/rooms/${R.vault.id}/messages?limit=20`)
  ok(JSON.stringify(aVault).includes(ct2), 'bob\'s encrypted message from B lands on A')
  const ptIn = (e, ...ps) => ps.some(x => e.req.includes(x) || (e.res || '').includes(x))
  const aToB = capture('b').filter(e => ptIn(e, pt, pt2, pt3))
  ok(aToB.length === 0, 'A -> B: no exchange carries a plaintext body for the encrypted Room', aToB.map(e => `${e.from} ${e.method} ${e.fpath}`))
  const bCreate = capture('a').filter(e => ptIn(e, pt2))
  ok(bCreate.length === 0, 'B -> A: the mirror drops a plaintext body before forwarding a new message in an encrypted Room to the origin', bCreate.map(e => `${e.from} ${e.method} ${e.fpath}: ${e.req.slice(0, 400)}`))
  const bEdit = capture('a').filter(e => ptIn(e, pt3))
  ok(bEdit.length === 0, 'B -> A: the mirror drops a plaintext body before forwarding an edit in an encrypted Room to the origin', bEdit.map(e => `${e.from} ${e.method} ${e.fpath}: ${e.req.slice(0, 400)}`))
  const aVault2 = await must(A, alice.tok, 'GET', `/rooms/${R.vault.id}/messages?limit=20`)
  ok(![pt, pt2, pt3].some(x => JSON.stringify(aVault2).includes(x)), 'A stores no plaintext for it')
  const bVault = await must(B, bob.tok, 'GET', `/rooms/${BR.vault}/messages?limit=20`)
  ok(![pt, pt2, pt3].some(x => JSON.stringify(bVault).includes(x)), 'B serves no plaintext for it')
  if (CQLSH.length) {
    const dumpB = cql(KS_B, 'SELECT plaintext, ciphertext FROM messages')
    const dumpA = cql(KS_A, 'SELECT plaintext, ciphertext FROM messages')
    ok(![pt, pt2, pt3].some(x => dumpB.includes(x)) && dumpB.includes(ct), 'B\'s table: ciphertext only')
    ok(![pt, pt2, pt3].some(x => dumpA.includes(x)) && dumpA.includes(ct2), 'A\'s table: ciphertext only')
  }
  void mV

  section('9. whole-run sweep of every server-to-server exchange')
  const stillPrivate = ['secret', 'staffChat', 'thread'].map(k => priv[k])
  const all = [...capture('a'), ...capture('b')]
  const leaks = all.filter(e => stillPrivate.some(p => e.req.includes(p.mark) || (e.res || '').includes(p.mark)))
  ok(leaks.length === 0, 'no exchange between a.test and b.test ever carried the text of a Room nobody on B could view', leaks.map(e => `${e.from} ${e.method} ${e.fpath}`))
  const idLeaks = all.filter(e => e.fpath !== DELETE_PATH && stillPrivate.some(p => e.req.includes(p.id) || (e.res || '').includes(p.id)))
  ok(idLeaks.length === 0, 'and none named one of its messages, except the delete', idLeaks.map(e => `${e.from} ${e.method} ${e.fpath}`))
  console.log(`      ${all.length} exchanges captured (${capture('b').length} into B, ${capture('a').length} into A)`)

  if (process.env.STARGATE_RECHECK_ROOMS === 'true') {
    section('10. durable membership loss without a gateway notification')
    // Fault injection is permitted only in this harness's disposable keyspace.
    // No API call means no SPACE_LEAVE, invalidation or gateway publish occurs.
    if (process.env.FED_E2E_DISPOSABLE !== '1' || !CQLSH.length || ![KS_A, KS_B].every(ks => /^fede2e_[a-z0-9_]+$/.test(ks)) || ![SP, BSP, bob.id, memberId(bobOnA)].every(id => /^\d+$/.test(id))) {
      throw new Error('refusing membership fault injection outside the disposable fixture')
    }
    const affected = await connect(B, bob, BSP); gws.push(affected)
    const unaffected = await connect(B, dan, BSP); gws.push(unaffected)
    ok(affected.ws.readyState === WebSocket.OPEN && unaffected.ws.readyState === WebSocket.OPEN, 'both recovery-test sockets start connected')
    // Change the origin too: deleting only a mirror row is local corruption, which
    // normal federation resync correctly repairs from a still-valid origin member.
    cql(KS_A, `CONSISTENCY QUORUM; DELETE FROM space_members WHERE space_id = ${SP} AND user_id = ${memberId(bobOnA)}`)
    cql(KS_B, `CONSISTENCY QUORUM; DELETE FROM space_members WHERE space_id = ${BSP} AND user_id = ${bob.id}`)
    const originMembershipAbsent = () => /\(0 rows\)/.test(cql(KS_A, `CONSISTENCY QUORUM; SELECT joined_at FROM space_members WHERE space_id = ${SP} AND user_id = ${memberId(bobOnA)}`))
    const mirrorMembershipAbsent = () => /\(0 rows\)/.test(cql(KS_B, `CONSISTENCY QUORUM; SELECT joined_at FROM space_members WHERE space_id = ${BSP} AND user_id = ${bob.id}`))
    ok(originMembershipAbsent() && mirrorMembershipAbsent(), 'fault removed canonical membership at origin and mirror without publication')
    ok(!!await waitFor(() => affected.ws.readyState === WebSocket.CLOSED, 45000), 'mirror closes stale membership socket without any permission notification')
    ok(!affected.events.some(e => ['SPACE_LEAVE', 'ROOM_LEAVE', 'SPACE_ROOM_DELETE', 'THREAD_MEMBER_UPDATE', 'THREAD_DELETE', 'SESSION_REVOKED'].includes(e.t)), 'no revocation notification triggered the socket closure')
    ok(originMembershipAbsent() && mirrorMembershipAbsent(), 'canonical revocation survives normal federation resync')
    const stillSignedIn = await req(B, bob.tok, 'GET', '/users/@me')
    ok(stillSignedIn.status === 200, 'membership reconciliation did not revoke the account session', stillSignedIn.status)
    const reconnected = await connect(B, bob, BSP); gws.push(reconnected)
    ok(!(reconnected.readyData.spaces || []).some(s => String(s.id) === BSP), 'fresh READY does not restore a space from the stale spaces_by_user index')
    ok(!(reconnected.readyData.space_rooms?.[BSP] || []).length, 'fresh READY exposes no rooms after canonical membership removal')
    ok(unaffected.ws.readyState === WebSocket.OPEN, 'another member keeps its connection')
    const recoveryMark = `RECOVERY-${SUF}`
    await send(alice, R.open.id, { plaintext: recoveryMark })
    ok(!!await waitFor(() => unaffected.events.some(e => e.t === 'MESSAGE_CREATE' && e.raw.includes(recoveryMark))), 'unaffected member still receives authorized room content')
    ok(!affected.events.some(e => e.raw.includes(recoveryMark)), 'closed stale socket receives no later room content')
    ok(!reconnected.events.some(e => e.raw.includes(recoveryMark)), 'reconnected removed member receives no later room content')
  }
} catch (err) {
  fail++
  failures.push('aborted: ' + err.message)
  console.log('FAIL  aborted: ' + (err.stack || err.message))
} finally {
  for (const g of gws) g.close()
}

const summary = { pass, fail, failures }
try { fs.writeFileSync(`${WORK}/privacy-result.json`, JSON.stringify(summary, null, 2)) } catch {}
console.log(`\n${pass} passed, ${fail} failed`)
if (fail) console.log('failed:\n  ' + failures.join('\n  '))
process.exit(fail ? 1 : 0)
