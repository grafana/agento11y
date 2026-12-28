import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { describe, test } from 'node:test';
import { trace } from '@opentelemetry/api';
import { Agento11yClient, configFromEnv, mergeConfig } from '../.test-dist/index.js';

// Same ceiling the experiments transport uses before it cancels a body.
const RESPONSE_CAP_BYTES = 8 << 20;
const CHUNK_BYTES = 64 * 1024;
// Extra bytes a client that keeps reading will accept. A client that stops at
// the cap must not let the server finish this suffix.
const EXTRA_BYTES = 2 << 20;
const SLACK_BYTES = 512 * 1024;

const PLACEHOLDER_TOKEN = 'placeholder-rating-token';
const PLACEHOLDER_TENANT = 'placeholder-tenant';

const ratingInput = {
  ratingId: 'rat-1',
  rating: 'CONVERSATION_RATING_VALUE_GOOD',
};

const hookRequest = {
  phase: 'preflight',
  context: { model: { provider: 'openai', name: 'gpt-4o' } },
  input: {},
};

const silentLogger = {
  debug() {},
  warn() {},
  error() {},
};

const noopExporter = {
  async exportGenerations() {
    return { results: [] };
  },
  async exportWorkflowSteps() {
    return { results: [] };
  },
};

// HTTP generation export is intentionally not covered. Those requests use
// generationExport.endpoint, which already follows AGENTO11Y_ENDPOINT, so a
// listener on the default helper port does not receive them.

function bearerAuthorization() {
  return `Bearer ${PLACEHOLDER_TOKEN}`;
}

function basicAuthorization() {
  return `Basic ${Buffer.from(`${PLACEHOLDER_TENANT}:${PLACEHOLDER_TOKEN}`, 'utf8').toString('base64')}`;
}

function authEnv(mode) {
  if (mode === 'bearer') {
    return {
      AGENTO11Y_AUTH_MODE: 'bearer',
      AGENTO11Y_AUTH_TOKEN: PLACEHOLDER_TOKEN,
    };
  }
  return {
    AGENTO11Y_AUTH_MODE: 'basic',
    AGENTO11Y_AUTH_TENANT_ID: PLACEHOLDER_TENANT,
    AGENTO11Y_AUTH_TOKEN: PLACEHOLDER_TOKEN,
  };
}

function expectedAuthorization(mode) {
  return mode === 'basic' ? basicAuthorization() : bearerAuthorization();
}

function assertBoundedFailure(error, stats) {
  assert.equal(stats.ended, false, 'helper response was read to completion');
  assert.ok(
    stats.bytes <= RESPONSE_CAP_BYTES + SLACK_BYTES,
    `helper response buffered ${stats.bytes} bytes before the client stopped`,
  );
  assert.ok(error instanceof Error, 'oversized helper response was accepted');
  assert.equal(
    /response too large/i.test(error.message),
    true,
    `error did not report a bounded response (message length ${error.message.length})`,
  );
  assert.ok(error.message.length < 1024, `error message retained ${error.message.length} bytes of the response`);
}

async function withEnv(vars, fn) {
  const previous = new Map();
  for (const key of Object.keys(process.env)) {
    if (key.startsWith('AGENTO11Y_') || key.startsWith('SIGIL_')) {
      previous.set(key, process.env[key]);
      delete process.env[key];
    }
  }
  for (const [key, value] of Object.entries(vars)) {
    process.env[key] = value;
  }
  try {
    await fn();
  } finally {
    for (const key of Object.keys(process.env)) {
      if (key.startsWith('AGENTO11Y_') || key.startsWith('SIGIL_')) delete process.env[key];
    }
    for (const [key, value] of previous) {
      process.env[key] = value;
    }
  }
}

function listenOversized(port, status) {
  const stats = {
    hits: 0,
    bytes: 0,
    authorization: '',
    path: '',
    ended: false,
    closed: false,
  };
  const chunk = Buffer.alloc(CHUNK_BYTES, 0x61);
  const server = createServer((request, response) => {
    stats.hits += 1;
    stats.authorization = typeof request.headers.authorization === 'string' ? request.headers.authorization : '';
    stats.path = request.url ?? '';
    request.resume();
    request.on('end', () => {
      response.writeHead(status, { 'content-type': 'application/json' });
      response.on('error', () => {});
      response.on('close', () => {
        stats.closed = true;
      });
      const write = () => {
        if (response.destroyed || response.writableEnded) return;
        if (stats.bytes >= RESPONSE_CAP_BYTES + EXTRA_BYTES) {
          response.end();
          stats.ended = true;
          return;
        }
        let ok = true;
        try {
          ok = response.write(chunk);
        } catch {
          return;
        }
        stats.bytes += chunk.length;
        if (!ok) response.once('drain', () => setImmediate(write));
        else setImmediate(write);
      };
      write();
    });
  });

  return new Promise((resolve, reject) => {
    server.once('error', reject);
    const onListening = () => {
      const address = server.address();
      const boundPort = address !== null && typeof address !== 'string' ? address.port : port;
      resolve({
        stats,
        url: `http://127.0.0.1:${boundPort}`,
        async settled() {
          const start = Date.now();
          while (!stats.closed && Date.now() - start < 1_000) {
            await new Promise((r) => setTimeout(r, 20));
          }
          await new Promise((r) => setTimeout(r, 50));
        },
        async close() {
          server.closeAllConnections?.();
          await new Promise((done) => server.close(() => done()));
        },
      });
    };
    if (port === 0) server.listen(0, '127.0.0.1', onListening);
    else server.listen(port, onListening);
  });
}

function cloudClient(hooks) {
  return new Agento11yClient({
    tracer: trace.getTracer('helper-response-limit-test'),
    logger: silentLogger,
    generationExporter: noopExporter,
    generationExport: { flushIntervalMs: 0 },
    ...(hooks !== undefined ? { hooks } : {}),
  });
}

describe('helper responses follow the configured host and stay bounded', { concurrency: false }, () => {
  test('AGENTO11Y_ENDPOINT selects the helper API host', () => {
    const cfg = configFromEnv({
      AGENTO11Y_ENDPOINT: 'https://agento11y.example',
      ...authEnv('bearer'),
    });
    assert.equal(new URL(cfg.api.endpoint).host, 'agento11y.example');
    assert.equal(cfg.generationExport.headers?.Authorization, bearerAuthorization());
  });

  test('SIGIL_ENDPOINT selects the helper API host', () => {
    const cfg = configFromEnv({
      SIGIL_ENDPOINT: 'https://agento11y.example',
      SIGIL_AUTH_MODE: 'bearer',
      SIGIL_AUTH_TOKEN: PLACEHOLDER_TOKEN,
    });
    assert.equal(new URL(cfg.api.endpoint).host, 'agento11y.example');
    assert.equal(cfg.generationExport.headers?.Authorization, bearerAuthorization());
  });

  test('an explicit helper URL wins over AGENTO11Y_ENDPOINT', () => {
    const cfg = mergeConfig(
      { api: { endpoint: 'https://helper.example/prefix' } },
      {
        AGENTO11Y_ENDPOINT: 'https://agento11y.example',
        ...authEnv('bearer'),
      },
    );
    assert.equal(cfg.api.endpoint, 'https://helper.example/prefix');
    assert.equal(new URL(cfg.generationExport.endpoint).host, 'agento11y.example');
  });

  for (const status of [200, 500]) {
    test(`submitConversationRating abandons an oversized HTTP ${status} body`, async () => {
      const helper = await listenOversized(0, status);
      const client = new Agento11yClient({
        tracer: trace.getTracer('helper-response-limit-test'),
        logger: silentLogger,
        generationExporter: noopExporter,
        generationExport: {
          protocol: 'http',
          endpoint: 'http://127.0.0.1:9',
          flushIntervalMs: 0,
          auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
        },
        api: { endpoint: helper.url },
      });
      try {
        let error;
        try {
          await client.submitConversationRating('conv-1', ratingInput);
        } catch (caught) {
          error = caught;
        }
        await helper.settled();
        assert.equal(helper.stats.hits, 1);
        assert.equal(helper.stats.path, '/api/v1/conversations/conv-1/ratings');
        assert.equal(helper.stats.authorization, bearerAuthorization());
        assertBoundedFailure(error, helper.stats);
      } finally {
        await client.shutdown();
        await helper.close();
      }
    });
  }

  for (const mode of ['bearer', 'basic']) {
    for (const status of [200, 500]) {
      test(`cloud ${mode} rating does not read an unbounded HTTP ${status} body from the default helper`, async () => {
        const squatter = await listenOversized(8080, status);
        const cloud = await listenOversized(0, status);
        try {
          await withEnv(
            {
              AGENTO11Y_ENDPOINT: cloud.url,
              AGENTO11Y_PROTOCOL: 'http',
              ...authEnv(mode),
            },
            async () => {
              const client = cloudClient();
              try {
                let error;
                try {
                  await client.submitConversationRating('conv-1', ratingInput);
                } catch (caught) {
                  error = caught;
                }
                if (squatter.stats.hits > 0) await squatter.settled();
                if (cloud.stats.hits > 0) await cloud.settled();
                if (squatter.stats.hits > 0) {
                  assert.equal(squatter.stats.authorization, expectedAuthorization(mode));
                }
                assert.equal(squatter.stats.hits, 0);
                assert.equal(cloud.stats.hits, 1);
                assert.equal(cloud.stats.path, '/api/v1/conversations/conv-1/ratings');
                assert.equal(cloud.stats.authorization, expectedAuthorization(mode));
                assertBoundedFailure(error, cloud.stats);
              } finally {
                await client.shutdown();
              }
            },
          );
        } finally {
          await squatter.close();
          await cloud.close();
        }
      });
    }
  }

  test('legacy SIGIL_ENDPOINT rating is sent to that host, not the default helper', async () => {
    const squatter = await listenOversized(8080, 200);
    const cloud = await listenOversized(0, 200);
    try {
      await withEnv(
        {
          SIGIL_ENDPOINT: cloud.url,
          SIGIL_PROTOCOL: 'http',
          SIGIL_AUTH_MODE: 'bearer',
          SIGIL_AUTH_TOKEN: PLACEHOLDER_TOKEN,
        },
        async () => {
          const client = cloudClient();
          try {
            let error;
            try {
              await client.submitConversationRating('conv-1', ratingInput);
            } catch (caught) {
              error = caught;
            }
            if (squatter.stats.hits > 0) await squatter.settled();
            if (cloud.stats.hits > 0) await cloud.settled();
            if (squatter.stats.hits > 0) {
              assert.equal(squatter.stats.authorization, bearerAuthorization());
            }
            assert.equal(squatter.stats.hits, 0);
            assert.equal(cloud.stats.hits, 1);
            assert.equal(cloud.stats.authorization, bearerAuthorization());
            assertBoundedFailure(error, cloud.stats);
          } finally {
            await client.shutdown();
          }
        },
      );
    } finally {
      await squatter.close();
      await cloud.close();
    }
  });

  test('an explicit helper URL is not replaced and still abandons an oversized body', async () => {
    const squatter = await listenOversized(8080, 200);
    const explicit = await listenOversized(0, 500);
    const ignored = await listenOversized(0, 200);
    try {
      await withEnv(
        {
          AGENTO11Y_ENDPOINT: ignored.url,
          AGENTO11Y_PROTOCOL: 'http',
          ...authEnv('bearer'),
        },
        async () => {
          const client = new Agento11yClient({
            tracer: trace.getTracer('helper-response-limit-test'),
            logger: silentLogger,
            generationExporter: noopExporter,
            generationExport: { flushIntervalMs: 0 },
            api: { endpoint: explicit.url },
          });
          try {
            let error;
            try {
              await client.submitConversationRating('conv-1', ratingInput);
            } catch (caught) {
              error = caught;
            }
            await explicit.settled();
            assert.equal(squatter.stats.hits, 0);
            assert.equal(ignored.stats.hits, 0);
            assert.equal(explicit.stats.hits, 1);
            assert.equal(explicit.stats.authorization, bearerAuthorization());
            assertBoundedFailure(error, explicit.stats);
          } finally {
            await client.shutdown();
          }
        },
      );
    } finally {
      await squatter.close();
      await explicit.close();
      await ignored.close();
    }
  });

  for (const status of [200, 500]) {
    test(`evaluateHook abandons an oversized HTTP ${status} body`, async () => {
      const helper = await listenOversized(0, status);
      await withEnv({}, async () => {
        const client = new Agento11yClient({
          tracer: trace.getTracer('helper-response-limit-test'),
          logger: silentLogger,
          generationExporter: noopExporter,
          generationExport: {
            protocol: 'http',
            endpoint: 'http://127.0.0.1:9',
            flushIntervalMs: 0,
            auth: { mode: 'bearer', bearerToken: PLACEHOLDER_TOKEN },
          },
          api: { endpoint: helper.url },
          hooks: { enabled: true, failOpen: false },
        });
        try {
          let error;
          try {
            await client.evaluateHook(hookRequest);
          } catch (caught) {
            error = caught;
          }
          await helper.settled();
          assert.equal(helper.stats.hits, 1);
          assert.equal(helper.stats.path, '/api/v1/hooks:evaluate');
          assert.equal(helper.stats.authorization, bearerAuthorization());
          assertBoundedFailure(error, helper.stats);
        } finally {
          await client.shutdown();
          await helper.close();
        }
      });
    });
  }

  test('evaluateHook with failOpen still stops reading an oversized body', async () => {
    const helper = await listenOversized(0, 500);
    await withEnv({}, async () => {
      const client = new Agento11yClient({
        tracer: trace.getTracer('helper-response-limit-test'),
        logger: silentLogger,
        generationExporter: noopExporter,
        generationExport: {
          protocol: 'http',
          endpoint: 'http://127.0.0.1:9',
          flushIntervalMs: 0,
          auth: { mode: 'basic', basicUser: PLACEHOLDER_TENANT, basicPassword: PLACEHOLDER_TOKEN },
        },
        api: { endpoint: helper.url },
        hooks: { enabled: true, failOpen: true },
      });
      try {
        let error;
        try {
          await client.evaluateHook(hookRequest);
        } catch (caught) {
          error = caught;
        }
        await helper.settled();
        assert.equal(helper.stats.hits, 1);
        assert.equal(helper.stats.path, '/api/v1/hooks:evaluate');
        assert.equal(helper.stats.authorization, basicAuthorization());
        assert.equal(helper.stats.ended, false, 'helper response was read to completion');
        assert.ok(
          helper.stats.bytes <= RESPONSE_CAP_BYTES + SLACK_BYTES,
          `helper response buffered ${helper.stats.bytes} bytes before the client stopped`,
        );
        if (error !== undefined) {
          assert.equal(
            /response too large/i.test(error.message),
            true,
            `error did not report a bounded response (message length ${error.message.length})`,
          );
          assert.ok(
            error.message.length < 1024,
            `error message retained ${error.message.length} bytes of the response`,
          );
        }
      } finally {
        await client.shutdown();
        await helper.close();
      }
    });
  });

  for (const mode of ['bearer', 'basic']) {
    test(`cloud ${mode} hook evaluation does not read an unbounded body from the default helper`, async () => {
      const squatter = await listenOversized(8080, 500);
      const cloud = await listenOversized(0, 500);
      try {
        await withEnv(
          {
            AGENTO11Y_ENDPOINT: cloud.url,
            AGENTO11Y_PROTOCOL: 'http',
            ...authEnv(mode),
          },
          async () => {
            const client = cloudClient({ enabled: true, failOpen: false });
            try {
              let error;
              try {
                await client.evaluateHook(hookRequest);
              } catch (caught) {
                error = caught;
              }
              if (squatter.stats.hits > 0) await squatter.settled();
              if (cloud.stats.hits > 0) await cloud.settled();
              if (squatter.stats.hits > 0) {
                assert.equal(squatter.stats.authorization, expectedAuthorization(mode));
              }
              assert.equal(squatter.stats.hits, 0);
              assert.equal(cloud.stats.hits, 1);
              assert.equal(cloud.stats.path, '/api/v1/hooks:evaluate');
              assert.equal(cloud.stats.authorization, expectedAuthorization(mode));
              assertBoundedFailure(error, cloud.stats);
            } finally {
              await client.shutdown();
            }
          },
        );
      } finally {
        await squatter.close();
        await cloud.close();
      }
    });
  }
});
