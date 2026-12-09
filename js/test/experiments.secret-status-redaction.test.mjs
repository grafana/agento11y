import assert from 'node:assert/strict';
import http from 'node:http';
import test from 'node:test';

import { ExperimentsClient } from '../.test-dist/experiments/client.js';
import { Experiment, withExperiment } from '../.test-dist/experiments/experiment.js';

// Obvious placeholders. Shapes match redaction/patterns.json (openai-project-key
// and connection-string) so a real call to redactSecretText replaces them.
function projectKeyPlaceholder() {
  return `sk-proj-${'a'.repeat(40)}`;
}

function connectionStringPlaceholder() {
  return 'postgres://placeholder:placeholder@db.example:5432/app';
}

function leakedMessage() {
  return `provider rejected credentials ${projectKeyPlaceholder()} using ${connectionStringPlaceholder()}`;
}

function assertStatusErrorRedacted(serialized, label) {
  assert.match(serialized, /provider rejected credentials/, `${label} dropped the failure text`);
  assert.match(serialized, /\[REDACTED:openai-project-key\]/, `${label} left the project key placeholder`);
  assert.match(serialized, /\[REDACTED:connection-string\]/, `${label} left the connection string placeholder`);
  assert.doesNotMatch(serialized, /sk-proj-/, `${label} uploaded the project key placeholder`);
  assert.doesNotMatch(serialized, /postgres:\/\//, `${label} uploaded the connection string placeholder`);
}

test('trial update and run finalize upload error text through the secret redactor', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    assert.equal(client.redactSecrets, true);

    await client.updateTrial('run-1', 'trial-1', { status: 'failed', error: leakedMessage() });
    await client.finalize('run-1', 'failed', { error: leakedMessage() });

    const update = seen.find((entry) => entry.method === 'PATCH');
    const finalize = seen.find((entry) => entry.url.endsWith(':finalize'));
    assert.ok(update, 'trial update was not sent');
    assert.ok(finalize, 'run finalize was not sent');
    assertStatusErrorRedacted(update.body, 'trial update');
    assertStatusErrorRedacted(finalize.body, 'run finalize');
  } finally {
    await close();
  }
});

test('markErrored stores the exception on the trial update without the secret', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    const experiment = await Experiment.start(client, { experimentId: 'run-1', name: 'smoke' });
    const trial = experiment.trial('add');
    await trial.start();
    trial.markErrored(new Error(leakedMessage()));
    await trial.close();

    const update = trialUpdate(seen);
    assert.equal(update.status, 'failed');
    assertStatusErrorRedacted(JSON.stringify(update), 'markErrored trial update');
  } finally {
    await close();
  }
});

test('closing a trial with a callback error redacts the uploaded trial error', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    const experiment = await Experiment.start(client, { experimentId: 'run-1', name: 'smoke' });
    const trial = experiment.trial('add');
    await trial.start();
    await trial.close({ error: leakedMessage() });

    assertStatusErrorRedacted(JSON.stringify(trialUpdate(seen)), 'close({error}) trial update');
  } finally {
    await close();
  }
});

test('a thrown trial callback redacts the trial error and still redacts score explanations', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    const experiment = await Experiment.start(client, { experimentId: 'run-1', name: 'smoke' });
    const leaked = leakedMessage();
    await assert.rejects(
      experiment.withTrial('add', (trial) => {
        trial.score('notes', 'kept', {
          explanation: leaked,
          evaluator: { evaluatorId: 'exact', version: '1' },
        });
        throw new Error(leaked);
      }),
    );

    const scores = seen.find((entry) => entry.url === '/api/v1/scores:export');
    assert.ok(scores, 'score export was not sent');
    assertStatusErrorRedacted(scores.body, 'score explanation');
    assertStatusErrorRedacted(JSON.stringify(trialUpdate(seen)), 'withTrial trial update');
  } finally {
    await close();
  }
});

test('a thrown string from a trial callback is redacted on the trial update', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    const experiment = await Experiment.start(client, { experimentId: 'run-1', name: 'smoke' });
    await assert.rejects(experiment.withTrial('add', () => Promise.reject(leakedMessage())));

    assertStatusErrorRedacted(JSON.stringify(trialUpdate(seen)), 'string rejection trial update');
  } finally {
    await close();
  }
});

test('a thrown run callback is redacted on the run finalize body', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    await assert.rejects(
      withExperiment(client, { experimentId: 'run-1', name: 'smoke' }, () => {
        throw new Error(leakedMessage());
      }),
    );

    const finalize = seen.find((entry) => entry.url.endsWith(':finalize'));
    assert.ok(finalize, 'run finalize was not sent');
    const payload = JSON.parse(finalize.body);
    assert.equal(payload.status, 'failed');
    assertStatusErrorRedacted(finalize.body, 'withExperiment finalize');
  } finally {
    await close();
  }
});

test('finalize options.error is redacted before the run finalize upload', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    const experiment = await Experiment.start(client, { experimentId: 'run-1', name: 'smoke' });
    await experiment.finalize('failed', { error: leakedMessage() });

    const finalize = seen.find((entry) => entry.url.endsWith(':finalize'));
    assert.ok(finalize, 'run finalize was not sent');
    assertStatusErrorRedacted(finalize.body, 'finalize options.error');
  } finally {
    await close();
  }
});

test('a trial close failure appended to the run error is redacted', async () => {
  const { endpoint, seen, close } = await startServer();
  const leaked = leakedMessage();
  try {
    const client = new ExperimentsClient({
      endpoint,
      ingestToken: 'tok',
      env: {},
      retry: { maxRetries: 0, initialBackoffMs: 0 },
      fetchImpl: async (url, init) => {
        if (init?.method === 'PATCH') {
          throw new Error(`socket hang up: ${leaked}`);
        }
        return fetch(url, init);
      },
    });
    const experiment = await Experiment.start(client, { experimentId: 'run-1', name: 'smoke' });
    const trial = experiment.trial('add');
    await trial.start();
    await assert.rejects(experiment.finalize('completed'));

    const finalize = seen.find((entry) => entry.url.endsWith(':finalize'));
    assert.ok(finalize, 'run finalize was not sent');
    const payload = JSON.parse(finalize.body);
    assert.equal(payload.status, 'failed');
    assert.match(payload.error, /trial close failed/);
    assertStatusErrorRedacted(finalize.body, 'trial close failure summary');
  } finally {
    await close();
  }
});

test('secret redaction can be turned off for status errors', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint, { redactSecrets: false });
    assert.equal(client.redactSecrets, false);
    await client.updateTrial('run-1', 'trial-1', { status: 'failed', error: leakedMessage() });
    await client.finalize('run-1', 'failed', { error: leakedMessage() });

    for (const entry of seen) {
      assert.match(entry.body, /sk-proj-/);
      assert.match(entry.body, /postgres:\/\//);
      assert.doesNotMatch(entry.body, /\[REDACTED:/);
    }
  } finally {
    await close();
  }
});

test('an error with no secret-shaped text is uploaded unchanged', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = newClient(endpoint);
    await client.updateTrial('run-1', 'trial-1', { status: 'failed', error: 'trial callback failed' });
    await client.finalize('run-1', 'failed', { error: 'run callback failed' });

    assert.equal(JSON.parse(seen[0].body).error, 'trial callback failed');
    assert.equal(JSON.parse(seen[1].body).error, 'run callback failed');
  } finally {
    await close();
  }
});

function newClient(endpoint, options = {}) {
  return new ExperimentsClient({
    endpoint,
    ingestToken: 'tok',
    env: {},
    retry: { maxRetries: 0, initialBackoffMs: 0 },
    ...options,
  });
}

function trialUpdate(seen) {
  const update = seen.find((entry) => entry.method === 'PATCH');
  assert.ok(update, 'trial update was not sent');
  return JSON.parse(update.body);
}

async function startServer() {
  const seen = [];
  const server = http.createServer((request, response) => {
    const chunks = [];
    request.on('data', (chunk) => chunks.push(chunk));
    request.on('end', () => {
      seen.push({
        method: request.method,
        url: request.url,
        body: Buffer.concat(chunks).toString('utf8'),
      });
      response.writeHead(200, { 'content-type': 'application/json' });
      response.end('{}');
    });
  });
  await new Promise((resolve, reject) => {
    server.listen(0, '127.0.0.1', (error) => (error ? reject(error) : resolve(undefined)));
  });
  const address = server.address();
  const port = typeof address === 'object' && address !== null ? address.port : 0;
  return {
    endpoint: `http://127.0.0.1:${port}`,
    seen,
    close: () => new Promise((resolve) => server.close(() => resolve(undefined))),
  };
}
