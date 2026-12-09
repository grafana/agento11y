import assert from 'node:assert/strict';
import http from 'node:http';
import test from 'node:test';

import { ExperimentsClient } from '../.test-dist/experiments/client.js';
import { Experiment, withExperiment } from '../.test-dist/experiments/experiment.js';

// Obvious stand-in. It matches the grafana cloud token pattern so the real
// redactor rewrites it, and it is not a credential.
const placeholderToken = `glc_${'placeholder'.repeat(3)}`;
const redactedToken = '[REDACTED:grafana-cloud-token]';

const runFields = {
  description: `run note ${placeholderToken} end`,
  tags: ['nightly', `label-${placeholderToken}`, 'safe'],
  metadata: {
    owner: 'qa',
    note: `see ${placeholderToken}`,
    count: 2,
    nested: { detail: placeholderToken, ok: true },
    list: ['plain', placeholderToken, { inner: `x ${placeholderToken} y` }],
  },
};

const redactedRunFields = {
  description: `run note ${redactedToken} end`,
  tags: ['nightly', `label-${redactedToken}`, 'safe'],
  metadata: {
    owner: 'qa',
    note: `see ${redactedToken}`,
    count: 2,
    nested: { detail: redactedToken, ok: true },
    list: ['plain', redactedToken, { inner: `x ${redactedToken} y` }],
  },
};

test('experiment start posts a redacted run description, tags, and metadata', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    assert.equal(client.redactSecrets, true);
    await Experiment.start(client, {
      experimentId: 'run-1',
      name: 'nightly',
      ...runFields,
      suite: { suiteId: 'suite-1', version: '3', testCases: [] },
      candidate: { agentName: 'runner', modelName: placeholderToken },
    });
    const body = upsertBody(seen);
    assert.equal(body.description, redactedRunFields.description);
    assert.deepEqual(body.tags, redactedRunFields.tags);
    assert.equal(body.metadata.owner, 'qa');
    assert.equal(body.metadata.note, redactedRunFields.metadata.note);
    assert.equal(body.metadata.count, 2);
    assert.deepEqual(body.metadata.nested, redactedRunFields.metadata.nested);
    assert.deepEqual(body.metadata.list, redactedRunFields.metadata.list);
    assert.equal(body.metadata.suite_id, 'suite-1');
    assert.equal(body.metadata.suite_version, '3');
    assert.equal(body.metadata.agent_name, 'runner');
    assert.equal(body.metadata.model_name, redactedToken);
    assert.equal(body.candidate.agent_name, 'runner');
    assert.equal(body.candidate.model_name, redactedToken);
    assert.equal(JSON.stringify(body).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('the experiments client redacts a run upsert when redaction is left on', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    await client.upsertExperiment({
      runId: 'run-1',
      name: 'nightly',
      ...runFields,
    });
    const body = upsertBody(seen);
    assert.equal(body.description, redactedRunFields.description);
    assert.deepEqual(body.tags, redactedRunFields.tags);
    assert.deepEqual(body.metadata, redactedRunFields.metadata);
    assert.equal(JSON.stringify(body).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('withExperiment redacts the run upsert before the callback runs', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    let upsertsBeforeCallback = 0;
    await withExperiment(client, { experimentId: 'run-1', name: 'nightly', ...runFields }, () => {
      upsertsBeforeCallback = seen.filter((request) => request.url === '/api/v1/experiment-runs:upsert').length;
    });
    assert.equal(upsertsBeforeCallback, 1);
    const body = upsertBody(seen);
    assert.equal(body.description, redactedRunFields.description);
    assert.deepEqual(body.tags, redactedRunFields.tags);
    assert.deepEqual(body.metadata, redactedRunFields.metadata);
    assert.equal(JSON.stringify(body).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('a run upsert keeps the original text when secret redaction is off', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({
      endpoint,
      ingestToken: 'ingest-placeholder',
      redactSecrets: false,
      env: {},
    });
    await client.upsertExperiment({ runId: 'run-1', name: 'nightly', ...runFields });
    const body = upsertBody(seen);
    assert.equal(body.description, runFields.description);
    assert.deepEqual(body.tags, runFields.tags);
    assert.deepEqual(body.metadata, runFields.metadata);
  } finally {
    await close();
  }
});

test('trial create redacts the test case snapshot and trial metadata', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    const testCase = {
      testCaseId: 'case-1',
      name: `name ${placeholderToken}`,
      description: `case ${placeholderToken}`,
      tags: [`tag-${placeholderToken}`, 'kept'],
      input: `prompt ${placeholderToken}`,
      expected: { answer: placeholderToken },
      metadata: { note: placeholderToken, nested: [placeholderToken] },
    };
    const experiment = await Experiment.start(client, {
      experimentId: 'run-1',
      name: 'nightly',
      suite: { suiteId: 'suite-1', version: '3', testCases: [testCase] },
    });
    const trial = experiment.trial(testCase, { metadata: { extra: `meta ${placeholderToken}` } });
    await trial.start();
    const body = jsonBody(seen, (request) => request.method === 'POST' && request.url.endsWith('/trials'));
    assert.equal(body.test_case.name, `name ${redactedToken}`);
    assert.equal(body.test_case.description, `case ${redactedToken}`);
    assert.deepEqual(body.test_case.tags, [`tag-${redactedToken}`, 'kept']);
    assert.deepEqual(body.test_case.input, { value: `prompt ${redactedToken}` });
    assert.deepEqual(body.test_case.expected, { answer: redactedToken });
    assert.deepEqual(body.test_case.metadata, { note: redactedToken, nested: [redactedToken] });
    assert.equal(body.metadata.extra, `meta ${redactedToken}`);
    assert.equal(body.metadata.test_case_name, `name ${redactedToken}`);
    assert.equal(JSON.stringify(body).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('the experiments client redacts a trial upsert when redaction is left on', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    await client.upsertTrial('run-1', {
      trialId: 'trial-1',
      testCaseId: 'case-1',
      testCase: {
        name: placeholderToken,
        description: `case ${placeholderToken}`,
        tags: [placeholderToken],
        input: { prompt: placeholderToken },
        metadata: { list: [placeholderToken] },
      },
      metadata: { extra: placeholderToken },
    });
    const body = jsonBody(seen, (request) => request.method === 'POST' && request.url.endsWith('/trials'));
    assert.equal(body.test_case.name, redactedToken);
    assert.equal(body.test_case.description, `case ${redactedToken}`);
    assert.deepEqual(body.test_case.tags, [redactedToken]);
    assert.deepEqual(body.test_case.input, { prompt: redactedToken });
    assert.deepEqual(body.test_case.metadata, { list: [redactedToken] });
    assert.equal(body.metadata.extra, redactedToken);
    assert.equal(JSON.stringify(body).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('trial close redacts the error posted on the trial update', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    const experiment = await Experiment.start(client, { experimentId: 'run-1', name: 'nightly' });
    const trial = experiment.trial('case-1');
    await trial.start();
    await trial.close({ error: new Error(`failed ${placeholderToken}`) });
    const body = jsonBody(seen, (request) => request.method === 'PATCH' && request.url.includes('/trials/'));
    assert.equal(body.error, `failed ${redactedToken}`);
    assert.equal(JSON.stringify(body).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('the experiments client redacts a trial update error and a finalize error', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    await client.updateTrial('run-1', 'trial-1', { status: 'failed', error: `failed ${placeholderToken}` });
    await client.finalize('run-1', 'failed', { error: `finalize ${placeholderToken}` });
    const trialBody = jsonBody(seen, (request) => request.method === 'PATCH');
    const finalizeBody = jsonBody(seen, (request) => request.url.endsWith(':finalize'));
    assert.equal(trialBody.error, `failed ${redactedToken}`);
    assert.equal(finalizeBody.error, `finalize ${redactedToken}`);
    assert.equal(trialBody.status, 'failed');
    assert.equal(finalizeBody.status, 'failed');
    assert.equal(JSON.stringify(trialBody).includes(placeholderToken), false);
    assert.equal(JSON.stringify(finalizeBody).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('a failed withExperiment redacts the error on the finalize request', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({ endpoint, ingestToken: 'ingest-placeholder', env: {} });
    await assert.rejects(
      withExperiment(client, { experimentId: 'run-1', name: 'nightly' }, () => {
        throw new Error(`callback ${placeholderToken}`);
      }),
      /callback /,
    );
    const body = jsonBody(seen, (request) => request.url.endsWith(':finalize'));
    assert.equal(body.error, `callback ${redactedToken}`);
    assert.equal(body.status, 'failed');
    assert.equal(JSON.stringify(body).includes(placeholderToken), false);
  } finally {
    await close();
  }
});

test('trial and finalize text is unchanged when secret redaction is off', async () => {
  const { endpoint, seen, close } = await startServer();
  try {
    const client = new ExperimentsClient({
      endpoint,
      ingestToken: 'ingest-placeholder',
      redactSecrets: false,
      env: {},
    });
    await client.upsertTrial('run-1', {
      trialId: 'trial-1',
      testCaseId: 'case-1',
      testCase: { description: placeholderToken },
      metadata: { extra: placeholderToken },
    });
    await client.updateTrial('run-1', 'trial-1', { error: placeholderToken });
    await client.finalize('run-1', 'failed', { error: placeholderToken });
    const trialCreate = jsonBody(seen, (request) => request.method === 'POST' && request.url.endsWith('/trials'));
    const trialUpdate = jsonBody(seen, (request) => request.method === 'PATCH');
    const finalized = jsonBody(seen, (request) => request.url.endsWith(':finalize'));
    assert.equal(trialCreate.test_case.description, placeholderToken);
    assert.equal(trialCreate.metadata.extra, placeholderToken);
    assert.equal(trialUpdate.error, placeholderToken);
    assert.equal(finalized.error, placeholderToken);
  } finally {
    await close();
  }
});

function upsertBody(seen) {
  return jsonBody(seen, (request) => request.method === 'POST' && request.url === '/api/v1/experiment-runs:upsert');
}

function jsonBody(seen, match) {
  const request = seen.find(match);
  assert.ok(request, 'expected experiment request was not sent');
  return JSON.parse(request.body);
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
  return {
    endpoint: `http://127.0.0.1:${address.port}`,
    seen,
    close: () => new Promise((resolve) => server.close(() => resolve(undefined))),
  };
}
