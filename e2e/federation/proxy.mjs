// Recording reverse proxy for the two-instance federation test.
//
//   node proxy.mjs <listen-port> <target-base-url> <log-file>
//
// Each instance advertises this proxy as its FEDERATION_PUBLIC_URL, and the other instance's
// FEDERATION_STATIC_PEERS points at it, so every server-to-server exchange between the two
// passes through here and is written to <log-file> as one JSON line: who sent it
// (X-Strafe-Instance), method, path, status, and both bodies. The signature covers the
// method, path, timestamp, nonce and body but not the host, so forwarding is transparent.
import http from 'node:http'
import fs from 'node:fs'

const [port, target, logFile] = process.argv.slice(2)
if (!port || !target || !logFile) {
  console.error('usage: node proxy.mjs <listen-port> <target-base-url> <log-file>')
  process.exit(2)
}
const out = fs.createWriteStream(logFile, { flags: 'a' })
const hopByHop = new Set(['host', 'connection', 'content-length', 'transfer-encoding', 'keep-alive', 'upgrade', 'accept-encoding'])

http.createServer((req, res) => {
  const chunks = []
  req.on('data', c => chunks.push(c))
  req.on('end', async () => {
    const reqBody = Buffer.concat(chunks)
    const headers = {}
    for (const [k, v] of Object.entries(req.headers)) if (!hopByHop.has(k)) headers[k] = v
    const entry = {
      at: new Date().toISOString(),
      from: req.headers['x-strafe-instance'] || '',
      method: req.method,
      path: req.url,
      req: reqBody.toString('utf8'),
    }
    try {
      const r = await fetch(target + req.url, {
        method: req.method,
        headers,
        body: reqBody.length && req.method !== 'GET' && req.method !== 'HEAD' ? reqBody : undefined,
        redirect: 'manual',
      })
      const resBody = Buffer.from(await r.arrayBuffer())
      const resHeaders = {}
      r.headers.forEach((v, k) => { if (k !== 'content-encoding' && k !== 'content-length' && k !== 'transfer-encoding' && k !== 'connection') resHeaders[k] = v })
      res.writeHead(r.status, resHeaders)
      res.end(resBody)
      entry.status = r.status
      entry.res = resBody.toString('utf8')
    } catch (err) {
      res.writeHead(502, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ error: 'proxy: ' + err.message }))
      entry.status = 502
      entry.res = String(err)
    }
    out.write(JSON.stringify(entry) + '\n')
  })
}).listen(Number(port), '127.0.0.1', () => console.log(`proxy :${port} -> ${target} (log ${logFile})`))
