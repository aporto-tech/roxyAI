// Black-box tests for the build command. No proxy process or credentials required.
import assert from 'node:assert/strict'
import { spawnSync, execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { after, test } from 'node:test'

const tmp = mkdtempSync(join(tmpdir(), 'aporto-build-'))
after(() => rmSync(tmp, { recursive: true, force: true }))
const builder = join(tmp, process.platform === 'win32' ? 'build.exe' : 'build')
const cwd = join(tmp, 'source')
execFileSync('go', ['build', '-o', builder, 'contrib/aporto/build/main.go'])
execFileSync('git', ['clone', '--quiet', '--local', '.', cwd])
const env = { ...process.env }
for (const key of Object.keys(env)) {
  if (key.startsWith('APORTO_DEVIN_') || key.startsWith('GIT_')) delete env[key]
}

const guard = 'ab'.repeat(32)
const profile = { ...env, APORTO_DEVIN_GUARD_SHA256: guard }
if (process.platform === 'darwin') {
  profile.APORTO_DEVIN_DIAGNOSTIC_DIR = '/private/test logs'
  profile.APORTO_DEVIN_MCP403_CHANNEL_ID = '42'
}

test('rejects partial diagnostics and malformed settings before building', () => {
  for (const settings of [env, { ...profile, APORTO_DEVIN_GUARD_SHA256: 'bad' },
    { ...profile, APORTO_DEVIN_DIAGNOSTIC_DIR: "/tmp/log' -X bad" },
    { ...profile, APORTO_DEVIN_MCP403_CHANNEL_ID: '0' }]) {
    const result = spawnSync(builder, ['-mac-diagnostics'], { cwd, env: settings, encoding: 'utf8' })
    assert.equal(result.status, 1)
    assert.match(result.stderr, /diagnostics require|must be a lowercase/)
    assert.ok(!result.stderr.includes(guard))
  }
})

test('stages the actual server with the checkout revision and private guard', () => {
  const head = execFileSync('git', ['rev-parse', 'HEAD'], { cwd, env, encoding: 'utf8' }).trim()
  const opts = process.platform === 'darwin' ? ['-mac-diagnostics'] : []
  const output = execFileSync(builder, opts, { cwd, env: { ...profile, GOFLAGS: '-overlay=missing.json', GOWORK: join(tmp, 'missing.work') }, encoding: 'utf8' })
  assert.ok(output.includes('commit=' + head) && !output.includes(guard))
  const [, sum, path] = output.match(/sha256=([a-f0-9]{64})  (.+)/)
  const binary = readFileSync(join(cwd, path))
  assert.equal(createHash('sha256').update(binary).digest('hex'), sum)
  assert.ok(binary.includes(guard))
  const [, stamp] = output.match(/built=(\S+)/)
  const help = spawnSync(join(cwd, path), ['-h'], { cwd, env, encoding: 'utf8', timeout: 10000 })
  assert.equal(help.status, 0)
  assert.ok((help.stdout + help.stderr).includes(`CLIProxyAPI Version: 8.1.8, Commit: ${head}, BuiltAt: ${stamp}`))
  if (process.platform === 'darwin') assert.ok(binary.includes(profile.APORTO_DEVIN_DIAGNOSTIC_DIR))
})

test('keeps portable builds independent of private settings', () => {
  const output = execFileSync(builder, [], { cwd, env, encoding: 'utf8' })
  assert.match(output, /single_attempt=1 devin_ping=1 guard=false mac_diagnostics=false/)
  const [, path] = output.match(/sha256=[a-f0-9]{64}  (.+)/)
  assert.ok(!readFileSync(join(cwd, path)).includes(guard))
})

test('refuses to label uncommitted source with the clean revision', () => {
  writeFileSync(join(cwd, 'cmd/server/local.go'), 'package main\n')
  const result = spawnSync(builder, [], { cwd, env, encoding: 'utf8' })
  assert.equal(result.status, 1)
  assert.match(result.stderr, /clean checkout/)
})
