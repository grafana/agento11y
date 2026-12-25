import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import http from 'node:http';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { ExperimentsClient } from '../.test-dist/experiments/client.js';
import { Trial } from '../.test-dist/experiments/experiment.js';
import { redactSecretText } from '../.test-dist/redaction.js';

const fixturesDir = join(dirname(fileURLToPath(import.meta.url)), '../../redaction/fixtures/');
const fixtures = JSON.parse(readFileSync(join(fixturesDir, 'strings.json'), 'utf8'));

/** A shared redaction fixture, referenced by id so the secret value stays in the fixture file. */
function fixture(id) {
  const found = fixtures.cases.find((entry) => entry.id === id);
  if (found === undefined) {
    throw new Error(`missing redaction fixture ${id}`);
  }
  return found;
}

const pemFixture = fixture('tier1-private-key-full');
const envFixture = fixture('tier2-env-secret-value-full');
const nameFixture = fixture('tier1-grafana-cloud-token-full');

function digest(value) {
  return createHash('sha256').update(value).digest('hex');
}

/**
 * The upload must not contain a string the secret redactor would change.
 * The failure names the field only, so the secret value is not printed.
 */
function assertNoRecognizedSecret(value, label) {
  if (value !== redactSecretText(value)) {
    assert.fail(`${label} still contains a recognized secret`);
  }
}

function clientFor(endpoint, options = {}) {
  return new ExperimentsClient({ endpoint, ingestToken: 'placeholder-token', env: {}, ...options });
}

function trialFor(endpoint, options = {}) {
  return Trial.fromRef(clientFor(endpoint, options), {
    experimentId: 'run-1',
    testCaseId: 'case-1',
    attempt: 1,
  });
}

async function captureUpload(run) {
  const seen = [];
  const server = http.createServer((request, response) => {
    const chunks = [];
    request.on('data', (chunk) => chunks.push(chunk));
    request.on('end', () => {
      seen.push({ url: request.url ?? '', body: Buffer.concat(chunks).toString('utf8') });
      response.writeHead(200, { 'content-type': 'application/json' });
      response.end(JSON.stringify({ artifact_id: 'art-1' }));
    });
  });
  await new Promise((resolve, reject) => {
    server.listen(0, '127.0.0.1', (error) => (error ? reject(error) : resolve(undefined)));
  });
  const address = server.address();
  if (address === null || typeof address === 'string') {
    throw new Error('test server did not bind a port');
  }
  try {
    await run(`http://127.0.0.1:${address.port}`);
  } finally {
    await new Promise((resolve) => server.close(() => resolve(undefined)));
  }
  return seen;
}

function uploadFrom(seen) {
  assert.equal(seen.length, 1, 'artifact upload sent one request');
  const url = new URL(seen[0].url, 'http://127.0.0.1');
  assert.equal(url.pathname.endsWith('/artifacts:upload'), true);
  return {
    body: seen[0].body,
    name: url.searchParams.get('name') ?? '',
    kind: url.searchParams.get('kind') ?? '',
    mime: url.searchParams.get('mime') ?? '',
  };
}

/** A refused upload sends nothing. A completed upload must not carry a recognized secret. */
function assertUploadKeepsSecret(seen) {
  if (seen.length === 0) {
    return;
  }
  const upload = uploadFrom(seen);
  assertNoRecognizedSecret(upload.body, `artifact body (kind=${upload.kind}, mime=${upload.mime || 'unset'})`);
  assertNoRecognizedSecret(upload.name, 'artifact name query');
}

test('secret redaction stays on unless the caller turns it off', () => {
  const client = new ExperimentsClient({ endpoint: 'http://127.0.0.1', ingestToken: 'placeholder-token', env: {} });
  assert.equal(client.redactSecrets, true);
});

test('a trial byte artifact carrying a private key is redacted before it is posted', async () => {
  assert.notEqual(pemFixture.input, pemFixture.expected);
  const seen = await captureUpload(async (endpoint) => {
    await trialFor(endpoint).artifact('captured.bin', { bytes: new TextEncoder().encode(pemFixture.input) });
  });
  assertUploadKeepsSecret(seen);
});

test('a trial byte artifact carrying an environment file is redacted before it is posted', async () => {
  assert.notEqual(envFixture.input, envFixture.expected);
  const seen = await captureUpload(async (endpoint) => {
    await trialFor(endpoint).artifact('captured.bin', {
      bytes: new TextEncoder().encode(`# copied environment\n${envFixture.input}\n`),
    });
  });
  assertUploadKeepsSecret(seen);
});

const nonTextUploads = [
  { kind: 'binary', mime: 'application/octet-stream' },
  { kind: 'file', mime: 'application/octet-stream' },
  { kind: 'binary', mime: '' },
  { kind: 'file', mime: 'application/x-pem-file' },
  { kind: 'blob', mime: 'application/octet-stream' },
  { kind: 'binary', mime: 'application/json' },
];

for (const upload of nonTextUploads) {
  const label = upload.mime.length > 0 ? `${upload.kind} ${upload.mime}` : `${upload.kind} with no mime`;
  test(`a ${label} artifact upload is redacted before it is posted`, async () => {
    const seen = await captureUpload(async (endpoint) => {
      await clientFor(endpoint).uploadArtifact({
        experimentId: 'run-1',
        parentId: 'trial-1',
        name: 'captured.bin',
        kind: upload.kind,
        ...(upload.mime.length > 0 ? { mime: upload.mime } : {}),
        content: new TextEncoder().encode(pemFixture.input),
      });
    });
    assertUploadKeepsSecret(seen);
  });
}

test('the artifact name on the upload query is redacted', async () => {
  assert.notEqual(nameFixture.input, nameFixture.expected);
  const seen = await captureUpload(async (endpoint) => {
    await trialFor(endpoint).artifact(nameFixture.input, {
      bytes: new TextEncoder().encode('plain notes'),
    });
  });
  assertUploadKeepsSecret(seen);
});

test('a text artifact is redacted on the same default client', async () => {
  const seen = await captureUpload(async (endpoint) => {
    await trialFor(endpoint).artifact('notes.txt', { text: pemFixture.input });
  });
  assertUploadKeepsSecret(seen);
});

test('turning secret redaction off leaves the artifact upload unchanged', async () => {
  const seen = await captureUpload(async (endpoint) => {
    await trialFor(endpoint, { redactSecrets: false }).artifact(nameFixture.input, {
      bytes: new TextEncoder().encode(pemFixture.input),
    });
  });
  const upload = uploadFrom(seen);
  assert.equal(digest(upload.body), digest(pemFixture.input));
  assert.equal(digest(upload.name), digest(nameFixture.input));
});
