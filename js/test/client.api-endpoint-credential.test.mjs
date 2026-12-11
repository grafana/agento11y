import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import test from 'node:test';

import { Agento11yClient } from '../.test-dist/index.js';

// Obvious placeholders. These are not credentials.
const placeholderToken = 'placeholder-token';
const placeholderTenant = 'placeholder-tenant';
const defaultApiHosts = ['127.0.0.1', '::1'];

const ratingBody = JSON.stringify({
  rating: {
    rating_id: 'rat-1',
    conversation_id: 'conv-1',
    rating: 'CONVERSATION_RATING_VALUE_GOOD',
    created_at: '2026-02-13T12:00:00Z',
  },
  summary: {
    total_count: 1,
    good_count: 1,
    bad_count: 0,
    latest_rating: 'CONVERSATION_RATING_VALUE_GOOD',
    latest_rated_at: '2026-02-13T12:00:00Z',
    has_bad_rating: false,
  },
});

const hookBody = JSON.stringify({ action: 'allow', evaluations: [] });

function bearerEnv(endpoint) {
  return {
    AGENTO11Y_ENDPOINT: endpoint,
    AGENTO11Y_PROTOCOL: 'none',
    AGENTO11Y_AUTH_MODE: 'bearer',
    AGENTO11Y_AUTH_TOKEN: placeholderToken,
  };
}

function basicEnv(endpoint) {
  return {
    AGENTO11Y_ENDPOINT: endpoint,
    AGENTO11Y_PROTOCOL: 'none',
    AGENTO11Y_AUTH_MODE: 'basic',
    AGENTO11Y_AUTH_TENANT_ID: placeholderTenant,
    AGENTO11Y_AUTH_TOKEN: placeholderToken,
  };
}

function legacyBearerEnv(endpoint) {
  return {
    SIGIL_ENDPOINT: endpoint,
    SIGIL_PROTOCOL: 'none',
    SIGIL_AUTH_MODE: 'bearer',
    SIGIL_AUTH_TOKEN: placeholderToken,
  };
}

function expectedBasicAuthorization() {
  return `Basic ${Buffer.from(`${placeholderTenant}:${placeholderToken}`, 'utf8').toString('base64')}`;
}

function clientFromEnv(env, inputConfig = {}) {
  const original = process.env;
  process.env = { ...original, ...env };
  try {
    return new Agento11yClient({
      logger: { debug() {}, warn() {}, error() {} },
      ...inputConfig,
    });
  } finally {
    process.env = original;
  }
}

function record(bucket) {
  return async (request, response) => {
    const chunks = [];
    for await (const chunk of request) {
      chunks.push(chunk);
    }
    bucket.push({
      path: request.url ?? '',
      authorization: request.headers.authorization,
    });
    const path = request.url ?? '';
    if (path.includes('/ratings')) {
      response.writeHead(200, { 'content-type': 'application/json' });
      response.end(ratingBody);
      return;
    }
    if (path.includes('/hooks:evaluate')) {
      response.writeHead(200, { 'content-type': 'application/json' });
      response.end(hookBody);
      return;
    }
    response.writeHead(404, { 'content-type': 'text/plain' });
    response.end('unexpected');
  };
}

async function listen(server, port, host) {
  await new Promise((resolve, reject) => {
    const onError = (error) => {
      server.off('listening', onListening);
      reject(error);
    };
    const onListening = () => {
      server.off('error', onError);
      resolve(undefined);
    };
    server.once('error', onError);
    server.once('listening', onListening);
    server.listen(port, host);
  });
}

async function close(server) {
  if (!server.listening) {
    return;
  }
  await new Promise((resolve, reject) => {
    server.close((error) => {
      if (error) {
        reject(error);
        return;
      }
      resolve(undefined);
    });
  });
}

async function startConfiguredEndpoint() {
  const hits = [];
  const server = createServer(record(hits));
  await listen(server, 0, '127.0.0.1');
  const address = server.address();
  if (address === null || typeof address === 'string') {
    throw new Error('failed to resolve configured endpoint address');
  }
  return {
    hits,
    endpoint: `http://127.0.0.1:${address.port}`,
    close: () => close(server),
  };
}

async function startDefaultApiListeners() {
  const hits = [];
  const servers = [];
  const errors = [];
  for (const host of defaultApiHosts) {
    const server = createServer(record(hits));
    try {
      await listen(server, 8080, host);
      servers.push(server);
    } catch (error) {
      errors.push(error);
      server.close();
    }
  }
  if (servers.length === 0) {
    throw new Error(
      `failed to bind the default helper API on port 8080: ${errors.map((error) => error.message).join('; ')}`,
    );
  }
  return {
    hits,
    close: async () => {
      await Promise.all(servers.map((server) => close(server)));
    },
  };
}

async function submitRating(client) {
  await client.submitConversationRating('conv-1', {
    ratingId: 'rat-1',
    rating: 'CONVERSATION_RATING_VALUE_GOOD',
  });
}

async function evaluatePreflight(client, override) {
  await client.evaluateHook(
    {
      phase: 'preflight',
      context: { model: { provider: 'openai', name: 'gpt-4o' } },
      input: {},
    },
    override,
  );
}

function assertCredentialStayedOnConfiguredEndpoint(configuredHits, defaultHits, expectedAuthorization, pathPart) {
  assert.equal(defaultHits.length, 0, 'default helper API accepted a request');
  assert.equal(configuredHits.length, 1);
  assert.equal(configuredHits[0].path.includes(pathPart), true);
  assert.equal(configuredHits[0].authorization, expectedAuthorization);
}

test.describe('helper API credential destination', { concurrency: 1 }, () => {
  test('submitConversationRating keeps a bearer export credential off the default local API', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(bearerEnv(configured.endpoint));
    try {
      await submitRating(client);
      assertCredentialStayedOnConfiguredEndpoint(
        configured.hits,
        defaults.hits,
        `Bearer ${placeholderToken}`,
        '/api/v1/conversations/conv-1/ratings',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('submitConversationRating keeps a basic export credential off the default local API', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(basicEnv(configured.endpoint));
    try {
      await submitRating(client);
      assertCredentialStayedOnConfiguredEndpoint(
        configured.hits,
        defaults.hits,
        expectedBasicAuthorization(),
        '/api/v1/conversations/conv-1/ratings',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('submitConversationRating keeps a legacy SIGIL bearer credential off the default local API', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(legacyBearerEnv(configured.endpoint));
    try {
      await submitRating(client);
      assertCredentialStayedOnConfiguredEndpoint(
        configured.hits,
        defaults.hits,
        `Bearer ${placeholderToken}`,
        '/api/v1/conversations/conv-1/ratings',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('submitConversationRating keeps an explicit default API endpoint from receiving the export credential', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(bearerEnv(configured.endpoint), {
      api: { endpoint: 'http://localhost:8080' },
    });
    try {
      await submitRating(client);
      assertCredentialStayedOnConfiguredEndpoint(
        configured.hits,
        defaults.hits,
        `Bearer ${placeholderToken}`,
        '/api/v1/conversations/conv-1/ratings',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('evaluateHook keeps a bearer export credential off the default local API when hooks are enabled', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(bearerEnv(configured.endpoint), {
      hooks: { enabled: true },
    });
    try {
      await evaluatePreflight(client);
      assertCredentialStayedOnConfiguredEndpoint(
        configured.hits,
        defaults.hits,
        `Bearer ${placeholderToken}`,
        '/api/v1/hooks:evaluate',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('evaluateHook keeps a basic export credential off the default local API when hooks are enabled', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(basicEnv(configured.endpoint), {
      hooks: { enabled: true },
    });
    try {
      await evaluatePreflight(client);
      assertCredentialStayedOnConfiguredEndpoint(
        configured.hits,
        defaults.hits,
        expectedBasicAuthorization(),
        '/api/v1/hooks:evaluate',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('evaluateHook override keeps a bearer export credential off the default local API', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(bearerEnv(configured.endpoint));
    try {
      await evaluatePreflight(client, { enabled: true });
      assertCredentialStayedOnConfiguredEndpoint(
        configured.hits,
        defaults.hits,
        `Bearer ${placeholderToken}`,
        '/api/v1/hooks:evaluate',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('evaluateHook does not send the export credential when hooks stay disabled', async () => {
    const configured = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(bearerEnv(configured.endpoint));
    try {
      const response = await client.evaluateHook({
        phase: 'preflight',
        context: { model: { provider: 'openai', name: 'gpt-4o' } },
        input: {},
      });
      assert.equal(response.action, 'allow');
      assert.equal(configured.hits.length, 0);
      assert.equal(defaults.hits.length, 0);
    } finally {
      await client.shutdown();
      await configured.close();
      await defaults.close();
    }
  });

  test('submitConversationRating still uses an explicit non-default API endpoint', async () => {
    const configured = await startConfiguredEndpoint();
    const explicit = await startConfiguredEndpoint();
    const defaults = await startDefaultApiListeners();
    const client = clientFromEnv(bearerEnv(configured.endpoint), {
      api: { endpoint: explicit.endpoint },
    });
    try {
      await submitRating(client);
      assert.equal(configured.hits.length, 0);
      assert.equal(defaults.hits.length, 0);
      assertCredentialStayedOnConfiguredEndpoint(
        explicit.hits,
        defaults.hits,
        `Bearer ${placeholderToken}`,
        '/api/v1/conversations/conv-1/ratings',
      );
    } finally {
      await client.shutdown();
      await configured.close();
      await explicit.close();
      await defaults.close();
    }
  });
});
