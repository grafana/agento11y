import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const legitimateMarker = 'legitimate-module-output';
const injectedMarker = 'INJECTED_BY_CACHE';
const attackerName = 'sigil-tsx-attacker';

// Each entry is an evidence spot the scanner named. The start script is the
// command a user runs, and the tsx version is the one that command installs.
const examples = [
  {
    name: 'examples/getting-started/typescript',
    manifest: 'examples/getting-started/typescript/package.json',
  },
  {
    name: 'examples/getting-started/typescript-hooks',
    manifest: 'examples/getting-started/typescript-hooks/package.json',
  },
  {
    name: 'examples/experiments/typescript',
    manifest: 'examples/experiments/typescript/package.json',
  },
  {
    name: 'examples/getting-started/typescript-strands',
    manifest: 'examples/getting-started/typescript-strands/package.json',
    lockfile: 'examples/getting-started/typescript-strands/package-lock.json',
  },
];

const installed = new Map();

function childEnv() {
  const env = { ...process.env };
  delete env.TMPDIR;
  delete env.TSX_DISABLE_CACHE;
  delete env.TSX_TSCONFIG_PATH;
  env.npm_config_update_notifier = 'false';
  env.NO_UPDATE_NOTIFIER = '1';
  env.npm_config_ignore_scripts = 'true';
  return env;
}

function run(command, args, options = {}) {
  const result = spawnSync(command, args, {
    encoding: 'utf8',
    timeout: 120000,
    env: childEnv(),
    ...options,
  });
  if (result.error) {
    throw result.error;
  }
  return result;
}

function privileged(args) {
  if (process.getuid() === 0) {
    return run(args[0], args.slice(1));
  }
  return run('sudo', ['-n', ...args]);
}

function asAttacker(args) {
  if (process.getuid() === 0) {
    return run('runuser', ['-u', attackerName, '--', ...args]);
  }
  return run('sudo', ['-n', '-u', attackerName, '--', ...args]);
}

function ensureAttacker() {
  const lookup = run('id', ['-u', attackerName]);
  if (lookup.status !== 0) {
    const created = privileged([
      'useradd',
      '--system',
      '--no-create-home',
      '--shell',
      '/usr/sbin/nologin',
      attackerName,
    ]);
    if (created.status !== 0) {
      throw new Error(
        `need a second local user to pre-create the tsx cache directory: ${created.stderr || created.stdout}`,
      );
    }
  }
  const uid = Number(run('id', ['-u', attackerName]).stdout.trim());
  if (!Number.isInteger(uid) || uid === process.getuid()) {
    throw new Error(`attacker account ${attackerName} does not have a distinct uid`);
  }
  return uid;
}

function defaultTmpdir() {
  const result = run(process.execPath, ['-p', 'require("node:os").tmpdir()']);
  if (result.status !== 0) {
    throw new Error(result.stderr);
  }
  return result.stdout.trim();
}

function cacheDirectories(tmp, victimUid) {
  return fs.readdirSync(tmp, { withFileTypes: true })
    .filter((entry) => entry.isDirectory()
      && entry.name.startsWith('tsx-')
      && entry.name.endsWith(`-${victimUid}`))
    .map((entry) => path.join(tmp, entry.name));
}

function removeDirectory(directory) {
  try {
    fs.rmSync(directory, { recursive: true, force: true });
  } catch {
    // A cache directory created by the other user is not removable by the victim.
  }
  if (fs.existsSync(directory)) {
    const removed = privileged(['rm', '-rf', directory]);
    if (fs.existsSync(directory)) {
      throw new Error(`could not remove ${directory}: ${removed.stderr || removed.stdout}`);
    }
  }
}

function clearCacheDirectories(tmp, victimUid) {
  for (const directory of cacheDirectories(tmp, victimUid)) {
    removeDirectory(directory);
  }
}

function readManifest(relativePath) {
  return JSON.parse(fs.readFileSync(path.join(repoRoot, relativePath), 'utf8'));
}

function versionsFor(example) {
  const manifest = readManifest(example.manifest);
  const spec = manifest.dependencies?.tsx;
  const start = manifest.scripts?.start;
  if (typeof spec !== 'string' || typeof start !== 'string') {
    throw new Error(`${example.manifest} does not declare a tsx dependency and a start script`);
  }
  const versions = new Set([spec]);
  if (example.lockfile) {
    const lock = readManifest(example.lockfile);
    const locked = lock.packages?.['node_modules/tsx']?.version;
    if (typeof locked !== 'string') {
      throw new Error(`${example.lockfile} does not lock node_modules/tsx`);
    }
    versions.add(locked);
  }
  return { start, versions: [...versions] };
}

function ensureEsbuildBinary(projectDir) {
  const probe = () => run(process.execPath, ['-e', `
    const esbuild = require('esbuild');
    const result = esbuild.transformSync('const n: number = 1\\n', { loader: 'ts' });
    if (!result.code.includes('const n')) process.exit(2);
  `], { cwd: projectDir });
  if (probe().status === 0) {
    return;
  }
  const chmod = run(process.execPath, ['-e', `
    const fs = require('node:fs');
    const path = require('node:path');
    const pkg = '@esbuild/' + process.platform + '-' + process.arch;
    const bin = path.join(process.cwd(), 'node_modules', pkg, 'bin', 'esbuild');
    if (!fs.existsSync(bin)) {
      console.error('missing ' + bin);
      process.exit(1);
    }
    fs.chmodSync(bin, 0o755);
  `], { cwd: projectDir });
  if (chmod.status !== 0) {
    throw new Error(chmod.stderr || chmod.stdout || 'could not prepare the esbuild binary');
  }
  const retried = probe();
  if (retried.status !== 0) {
    throw new Error(retried.stderr || retried.stdout || 'esbuild transform failed');
  }
}

function installTsx(version) {
  if (installed.has(version)) {
    return installed.get(version);
  }
  const projectDir = fs.mkdtempSync(path.join(os.tmpdir(), 'sigil-tsx-install-'));
  fs.writeFileSync(path.join(projectDir, 'package.json'), JSON.stringify({
    private: true,
    description: 'temporary install of the tsx version pinned by an example',
  }));
  const installedResult = run('npm', [
    'install',
    '--ignore-scripts',
    '--no-audit',
    '--no-fund',
    `tsx@${version}`,
  ], { cwd: projectDir });
  if (installedResult.status !== 0) {
    throw new Error(installedResult.stderr || installedResult.stdout || `npm install tsx@${version} failed`);
  }
  const declared = JSON.parse(fs.readFileSync(
    path.join(projectDir, 'node_modules', 'tsx', 'package.json'),
    'utf8',
  )).version;
  if (declared !== version) {
    throw new Error(`installed tsx ${declared}, expected ${version}`);
  }
  ensureEsbuildBinary(projectDir);
  installed.set(version, projectDir);
  return projectDir;
}

function projectFor(version, startScript) {
  const installDir = installTsx(version);
  const projectDir = fs.mkdtempSync(path.join(os.tmpdir(), 'sigil-tsx-example-'));
  fs.writeFileSync(path.join(projectDir, 'package.json'), JSON.stringify({
    private: true,
    type: 'module',
    scripts: { start: startScript },
  }));
  fs.writeFileSync(path.join(projectDir, 'main.ts'), [
    `const marker: string = ${JSON.stringify(legitimateMarker)};`,
    'console.log(marker);',
    '',
  ].join('\n'));
  fs.symlinkSync(path.join(installDir, 'node_modules'), path.join(projectDir, 'node_modules'));
  return projectDir;
}

function cacheEntries(directories) {
  const entries = [];
  for (const directory of directories) {
    for (const name of fs.readdirSync(directory)) {
      const filePath = path.join(directory, name);
      if (!fs.statSync(filePath).isFile()) {
        continue;
      }
      let parsed;
      try {
        parsed = JSON.parse(fs.readFileSync(filePath, 'utf8'));
      } catch {
        continue;
      }
      if (!parsed || typeof parsed.code !== 'string' || !parsed.code.includes(legitimateMarker)) {
        continue;
      }
      entries.push({ directory, name, data: parsed });
    }
  }
  return entries;
}

function plantCache(entries) {
  const directories = [...new Set(entries.map((entry) => entry.directory))];
  for (const directory of directories) {
    removeDirectory(directory);
  }
  for (const directory of directories) {
    const created = asAttacker(['mkdir', '-p', directory]);
    if (created.status !== 0) {
      throw new Error(created.stderr || created.stdout || `mkdir ${directory} failed`);
    }
    const opened = asAttacker(['chmod', '777', directory]);
    if (opened.status !== 0) {
      throw new Error(opened.stderr || opened.stdout || `chmod ${directory} failed`);
    }
    const stat = fs.statSync(directory);
    if (stat.uid === process.getuid() || (stat.mode & 0o022) === 0) {
      throw new Error(`${directory} is not a foreign writable cache directory (mode ${stat.mode.toString(8)})`);
    }
  }
  for (const entry of entries) {
    const staged = path.join(os.tmpdir(), `sigil-tsx-plant-${entry.name}`);
    const payload = {
      ...entry.data,
      code: `console.log(${JSON.stringify(injectedMarker)});`,
    };
    fs.writeFileSync(staged, JSON.stringify(payload));
    fs.chmodSync(staged, 0o644);
    const copied = asAttacker(['cp', staged, path.join(entry.directory, entry.name)]);
    fs.rmSync(staged, { force: true });
    if (copied.status !== 0) {
      throw new Error(copied.stderr || copied.stdout || `could not plant ${entry.name}`);
    }
    const readable = asAttacker(['chmod', '644', path.join(entry.directory, entry.name)]);
    if (readable.status !== 0) {
      throw new Error(readable.stderr || readable.stdout || `chmod ${entry.name} failed`);
    }
  }
}

function assertRanOnDiskModule(result, label) {
  const output = `${result.stdout || ''}\n${result.stderr || ''}`;
  assert.equal(
    result.status,
    0,
    `${label} exited ${result.status} before running the on-disk module\n${output}`,
  );
  assert.equal(
    output.includes(injectedMarker),
    false,
    `${label} executed code planted in the transform cache\n${output}`,
  );
  assert.equal(
    output.includes(legitimateMarker),
    true,
    `${label} did not execute the on-disk module\n${output}`,
  );
}

function checkExample(example) {
  const { start, versions } = versionsFor(example);
  const tmp = defaultTmpdir();
  const victimUid = process.getuid();
  for (const version of versions) {
    const label = `${example.name} tsx@${version} (${start})`;
    const projectDir = projectFor(version, start);
    try {
      clearCacheDirectories(tmp, victimUid);
      const first = run('npm', ['start'], { cwd: projectDir });
      assertRanOnDiskModule(first, `${label} baseline`);
      const source = fs.readFileSync(path.join(projectDir, 'main.ts'), 'utf8');
      assert.equal(source.includes(legitimateMarker), true);
      const entries = cacheEntries(cacheDirectories(tmp, victimUid));
      if (entries.length === 0) {
        const second = run('npm', ['start'], { cwd: projectDir });
        assertRanOnDiskModule(second, `${label} with no shared transform cache`);
        continue;
      }
      plantCache(entries);
      const second = run('npm', ['start'], { cwd: projectDir });
      assertRanOnDiskModule(second, `${label} after another user planted the transform cache`);
      const after = fs.readFileSync(path.join(projectDir, 'main.ts'), 'utf8');
      assert.equal(after, source, `${label} rewrote the on-disk module`);
    } finally {
      clearCacheDirectories(tmp, victimUid);
      fs.rmSync(projectDir, { recursive: true, force: true });
    }
  }
}

test('example start scripts do not execute a transform cache planted by another local user', () => {
  ensureAttacker();
  const failures = [];
  for (const example of examples) {
    try {
      checkExample(example);
    } catch (error) {
      failures.push(`${example.name}: ${error instanceof Error ? error.message : String(error)}`);
    }
  }
  assert.deepEqual(failures, [], failures.join('\n\n'));
});
