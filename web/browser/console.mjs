import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises'
import { createServer } from 'node:net'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { chromium } from 'playwright'

async function availablePort() {
  const listener = createServer()
  listener.listen(0, '127.0.0.1')
  await once(listener, 'listening')
  const { port } = listener.address()
  await new Promise((resolve, reject) => {
    listener.close((error) => error ? reject(error) : resolve())
  })
  return port
}

test('embedded console accepts a launch link, survives reload, and clears a rejected token', {
  timeout: 60_000,
}, async (t) => {
  const home = await mkdtemp(join(tmpdir(), 'carlos-web-'))
  await mkdir(join(home, '.carlos'))
  await writeFile(join(home, '.carlos', 'config.yaml'), 'user_name: Browser Tester\n', { mode: 0o600 })

  const port = await availablePort()
  const origin = `http://127.0.0.1:${port}`
  const cli = spawn(resolve('../carlos'), ['web', '--port', String(port)], {
    cwd: home,
    env: { HOME: home, PATH: '/usr/bin:/bin' },
    stdio: ['ignore', 'ignore', 'pipe'],
  })
  const exited = once(cli, 'exit')
  t.after(async () => {
    cli.kill('SIGTERM')
    await exited
    await rm(home, { recursive: true, force: true })
  })

  let launchURL
  const lines = createInterface({ input: cli.stderr })
  for await (const line of lines) {
    // The piped banner includes the launch link. Keep its token out of logs.
    const match = line.match(/open: (http:\/\/\S+\/#token=[\da-f]{64}$)/)
    if (match) {
      launchURL = match[1]
      break
    }
  }
  assert.ok(launchURL, 'carlos did not print a launch URL')
  const ready = AbortSignal.timeout(10_000)
  while (!await fetch(origin, { signal: ready }).then((response) => response.ok, () => false)) {
    await delay(100, undefined, { signal: ready })
  }
  const launch = new URL(launchURL)
  launch.searchParams.set('launch', '1')

  const browser = await chromium.launch()
  t.after(() => browser.close())
  const page = await browser.newPage()
  await page.route("**/*", (route) => {
    return new URL(route.request().url()).origin === origin ? route.continue() : route.abort()
  })
  const storageKey = 'carlos.web.token'
  const storedToken = () => page.evaluate((key) => sessionStorage.getItem(key), storageKey)

  async function checkMeta(navigate, status, label) {
    const [response] = await Promise.all([
      page.waitForResponse((response) => response.url() === `${origin}/api/meta`),
      navigate(),
    ])
    assert.equal(response.status(), status)
    await page.locator('.conn').filter({ hasText: label }).waitFor()
  }

  await checkMeta(() => page.goto(origin), 401, 'offline')
  assert.equal(await storedToken(), null)
  await checkMeta(() => page.goto(launch.href), 200, 'live')
  assert.equal(new URL(page.url()).hash, '')
  assert.equal(Boolean(await storedToken()), true)
  await checkMeta(() => page.reload(), 200, 'live')
  await checkMeta(() => page.goto(`${origin}/?expired=1#token=expired`), 401, 'offline')
  assert.equal(await storedToken(), null)
  assert.equal(new URL(page.url()).hash, '')
})
