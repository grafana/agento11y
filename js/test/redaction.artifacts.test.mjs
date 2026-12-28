import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import * as grpc from '@grpc/grpc-js';
import * as protoLoader from '@grpc/proto-loader';
import { trace } from '@opentelemetry/api';
import {
  Agento11yClient,
  anthropic,
  createSecretRedactionSanitizer,
  defaultConfig,
  gemini,
  openai,
} from '../.test-dist/index.js';

/**
 * Security property: when the built-in secret-redaction sanitizer is enabled,
 * a high-confidence token removed from normalized generation content must not
 * remain recoverable from any raw artifact the generation export sends.
 * The marker proves the surrounding captured text was still exported.
 */

const __filename = fileURLToPath(import.meta.url);
const __dirname = dirname(__filename);
const protoPath = join(__dirname, '../proto/agento11y/v1/generation_ingest.proto');
const MARKER = 'kept-context';
const DECODED_HTTP_KEYS = new Set(['payload', 'input_schema_json', 'input_json', 'content_json']);

function highConfidenceToken() {
  return `glc_${'placeholder'.repeat(3)}`;
}

function marked(label, token) {
  return `${label} ${MARKER} ${token}`;
}

test('secret redaction sanitizer keeps high-confidence tokens out of exported raw artifacts', async (t) => {
  const token = highConfidenceToken();

  await t.test('openai chat completions over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      openai.chat.completions.create(
        client,
        {
          model: 'gpt-5',
          messages: [
            { role: 'system', content: marked('policy', token) },
            { role: 'user', content: 'hello' },
            { role: 'assistant', content: marked('earlier', token) },
            { role: 'tool', tool_call_id: 'call-1', content: marked('result', token) },
          ],
          tools: [
            {
              type: 'function',
              function: {
                name: 'lookup',
                description: marked('lookup', token),
                parameters: {
                  type: 'object',
                  properties: { q: { type: 'string', description: marked('field', token) } },
                },
              },
            },
          ],
        },
        async () => ({
          id: 'resp-chat',
          model: 'gpt-5',
          choices: [
            {
              index: 0,
              finish_reason: 'stop',
              message: {
                role: 'assistant',
                content: marked('answer', token),
                tool_calls: [
                  {
                    id: 'call-2',
                    type: 'function',
                    function: { name: 'lookup', arguments: JSON.stringify({ q: marked('arg', token) }) },
                  },
                ],
              },
            },
          ],
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('openai chat completions stream over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      openai.chat.completions.stream(
        client,
        {
          model: 'gpt-5',
          stream: true,
          messages: [
            { role: 'system', content: marked('policy', token) },
            { role: 'user', content: 'hello' },
          ],
          tools: [
            {
              type: 'function',
              function: {
                name: 'lookup',
                description: marked('lookup', token),
                parameters: { type: 'object', properties: { q: { type: 'string' } } },
              },
            },
          ],
        },
        async () => ({
          outputText: marked('answer', token),
          events: [
            {
              id: 'evt-1',
              model: 'gpt-5',
              choices: [{ index: 0, delta: { content: marked('delta', token) } }],
            },
          ],
          finalResponse: {
            id: 'resp-chat-stream',
            model: 'gpt-5',
            choices: [
              {
                index: 0,
                finish_reason: 'stop',
                message: { role: 'assistant', content: marked('answer', token) },
              },
            ],
          },
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('openai responses over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      openai.responses.create(
        client,
        {
          model: 'gpt-5',
          instructions: marked('policy', token),
          input: [
            { type: 'message', role: 'user', content: [{ type: 'input_text', text: 'hello' }] },
            { type: 'function_call_output', call_id: 'call-1', output: marked('result', token) },
          ],
          tools: [
            {
              type: 'function',
              name: 'lookup',
              description: marked('lookup', token),
              parameters: {
                type: 'object',
                properties: { q: { type: 'string', description: marked('field', token) } },
              },
            },
          ],
        },
        async () => ({
          id: 'resp-responses',
          model: 'gpt-5',
          output: [
            {
              type: 'message',
              role: 'assistant',
              content: [{ type: 'output_text', text: marked('answer', token) }],
            },
          ],
          status: 'completed',
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('openai responses stream over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      openai.responses.stream(
        client,
        {
          model: 'gpt-5',
          stream: true,
          instructions: marked('policy', token),
          input: 'hello',
          tools: [{ type: 'function', name: 'lookup', description: marked('lookup', token) }],
        },
        async () => ({
          outputText: marked('answer', token),
          events: [{ type: 'response.output_text.delta', delta: marked('delta', token) }],
          finalResponse: {
            id: 'resp-responses-stream',
            model: 'gpt-5',
            output: [
              {
                type: 'message',
                role: 'assistant',
                content: [{ type: 'output_text', text: marked('answer', token) }],
              },
            ],
            status: 'completed',
          },
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('anthropic messages over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      anthropic.messages.create(
        client,
        {
          model: 'claude-sonnet-4-5',
          max_tokens: 32,
          system: marked('policy', token),
          messages: [
            { role: 'user', content: 'hello' },
            {
              role: 'user',
              content: [{ type: 'tool_result', tool_use_id: 'call-1', content: marked('result', token) }],
            },
          ],
          tools: [
            {
              name: 'lookup',
              description: marked('lookup', token),
              input_schema: {
                type: 'object',
                properties: { q: { type: 'string', description: marked('field', token) } },
              },
            },
          ],
        },
        async () => ({
          id: 'resp-anthropic',
          model: 'claude-sonnet-4-5',
          role: 'assistant',
          content: [
            { type: 'text', text: marked('answer', token) },
            { type: 'tool_use', id: 'call-2', name: 'lookup', input: { q: marked('arg', token) } },
          ],
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('anthropic messages stream over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      anthropic.messages.stream(
        client,
        {
          model: 'claude-sonnet-4-5',
          max_tokens: 32,
          system: marked('policy', token),
          messages: [{ role: 'user', content: 'hello' }],
          tools: [{ name: 'lookup', description: marked('lookup', token), input_schema: { type: 'object' } }],
        },
        async () => ({
          outputText: marked('answer', token),
          events: [{ type: 'content_block_delta', delta: { type: 'text_delta', text: marked('delta', token) } }],
          finalResponse: {
            id: 'resp-anthropic-stream',
            model: 'claude-sonnet-4-5',
            role: 'assistant',
            content: [{ type: 'text', text: marked('answer', token) }],
          },
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('gemini generateContent over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      gemini.models.generateContent(
        client,
        'gemini-2.5-pro',
        [
          { role: 'user', parts: [{ text: 'hello' }] },
          { role: 'model', parts: [{ text: marked('earlier', token) }] },
          {
            role: 'user',
            parts: [{ functionResponse: { name: 'lookup', response: { output: marked('result', token) } } }],
          },
        ],
        {
          systemInstruction: marked('policy', token),
          tools: [
            {
              functionDeclarations: [
                {
                  name: 'lookup',
                  description: marked('lookup', token),
                  parametersJsonSchema: {
                    type: 'object',
                    properties: { q: { type: 'string', description: marked('field', token) } },
                  },
                },
              ],
            },
          ],
        },
        async () => ({
          responseId: 'resp-gemini',
          modelVersion: 'gemini-2.5-pro',
          candidates: [
            {
              finishReason: 'STOP',
              content: { role: 'model', parts: [{ text: marked('answer', token) }] },
            },
          ],
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('gemini generateContentStream over HTTP', async () => {
    const text = await exportOverHTTP((client) =>
      gemini.models.generateContentStream(
        client,
        'gemini-2.5-pro',
        [{ role: 'user', parts: [{ text: 'hello' }] }],
        {
          systemInstruction: marked('policy', token),
          tools: [{ functionDeclarations: [{ name: 'lookup', description: marked('lookup', token) }] }],
        },
        async () => ({
          outputText: marked('answer', token),
          responses: [
            {
              candidates: [
                {
                  content: { role: 'model', parts: [{ text: marked('delta', token) }] },
                },
              ],
            },
          ],
          finalResponse: {
            responseId: 'resp-gemini-stream',
            modelVersion: 'gemini-2.5-pro',
            candidates: [
              {
                finishReason: 'STOP',
                content: { role: 'model', parts: [{ text: marked('answer', token) }] },
              },
            ],
          },
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });

  await t.test('recorder JSON and plain-text artifacts over HTTP', async () => {
    const text = await exportOverHTTP(async (client) => {
      const recorder = client.startGeneration({
        model: { provider: 'openai', name: 'gpt-5' },
        systemPrompt: marked('policy', token),
        tools: [
          {
            name: 'lookup',
            description: marked('lookup', token),
            inputSchemaJSON: JSON.stringify({ description: marked('field', token) }),
          },
        ],
      });
      recorder.setResult({
        input: [{ role: 'tool', content: marked('result', token) }],
        output: [
          {
            role: 'assistant',
            content: marked('answer', token),
            parts: [
              {
                type: 'tool_call',
                toolCall: { id: 'call-1', name: 'lookup', inputJSON: JSON.stringify({ q: marked('arg', token) }) },
              },
            ],
          },
        ],
        artifacts: [
          {
            type: 'request',
            name: 'request.json',
            mimeType: 'application/json',
            payload: JSON.stringify({ system: marked('policy', token), note: marked('json', token) }),
          },
          {
            type: 'response',
            name: 'notes.txt',
            mimeType: 'text/plain',
            payload: marked('plain', token),
          },
        ],
      });
      recorder.end();
    });
    assertExportRedacted(text, token);
  });

  await t.test('request artifacts follow enabled input redaction over HTTP', async () => {
    const text = await exportOverHTTP(
      (client) =>
        openai.chat.completions.create(
          client,
          {
            model: 'gpt-5',
            messages: [
              { role: 'system', content: 'plain policy' },
              { role: 'user', content: marked('note', token) },
            ],
          },
          async () => ({
            id: 'resp-user',
            model: 'gpt-5',
            choices: [{ index: 0, finish_reason: 'stop', message: { role: 'assistant', content: 'ok' } }],
          }),
          { rawArtifacts: true },
        ),
      { redactInputMessages: true },
    );
    assertExportRedacted(text, token);
  });

  await t.test('openai chat completions over gRPC', async () => {
    const text = await exportOverGRPC((client) =>
      openai.chat.completions.create(
        client,
        {
          model: 'gpt-5',
          messages: [
            { role: 'system', content: marked('policy', token) },
            { role: 'user', content: 'hello' },
            { role: 'tool', tool_call_id: 'call-1', content: marked('result', token) },
          ],
          tools: [
            {
              type: 'function',
              function: {
                name: 'lookup',
                description: marked('lookup', token),
                parameters: {
                  type: 'object',
                  properties: { q: { type: 'string', description: marked('field', token) } },
                },
              },
            },
          ],
        },
        async () => ({
          id: 'resp-grpc',
          model: 'gpt-5',
          choices: [
            {
              index: 0,
              finish_reason: 'stop',
              message: { role: 'assistant', content: marked('answer', token) },
            },
          ],
        }),
        { rawArtifacts: true },
      ),
    );
    assertExportRedacted(text, token);
  });
});

function assertExportRedacted(parts, token) {
  assert.equal(parts.normalized.includes(MARKER), true);
  assert.equal(parts.normalized.includes(token), false);
  assert.equal(parts.artifacts.includes(token), false);
}

async function exportOverHTTP(record, options = {}) {
  const bodies = [];
  const server = createServer(async (request, response) => {
    const chunks = [];
    for await (const chunk of request) {
      chunks.push(chunk);
    }
    const body = Buffer.concat(chunks).toString('utf8');
    bodies.push(body);
    const payload = JSON.parse(body);
    response.writeHead(200, { 'content-type': 'application/json' });
    response.end(
      JSON.stringify({
        results: (payload.generations ?? []).map((generation) => ({
          generation_id: generation.id,
          accepted: true,
        })),
      }),
    );
  });

  await listen(server);
  const address = server.address();
  if (address === null || typeof address === 'string') {
    throw new Error('failed to resolve HTTP export address');
  }

  const defaults = defaultConfig();
  const client = new Agento11yClient({
    tracer: trace.getTracer('agento11y-sdk-js-test'),
    generationExport: {
      ...defaults.generationExport,
      protocol: 'http',
      endpoint: `http://127.0.0.1:${address.port}`,
      batchSize: 1,
      flushIntervalMs: 60_000,
      maxRetries: 0,
    },
    generationSanitizer: createSecretRedactionSanitizer(
      { redactInputMessages: options.redactInputMessages === true },
      {},
    ),
  });

  try {
    await record(client);
    await client.flush();
  } finally {
    await client.shutdown();
    await close(server);
  }

  assert.ok(bodies.length > 0);
  return combineExports(bodies.map(splitHTTPExport));
}

async function exportOverGRPC(record) {
  const received = [];
  const grpcServer = await startGRPCServer((request) => {
    for (const generation of request.generations ?? []) {
      received.push(generation);
    }
  });

  const defaults = defaultConfig();
  const client = new Agento11yClient({
    tracer: trace.getTracer('agento11y-sdk-js-test'),
    generationExport: {
      ...defaults.generationExport,
      protocol: 'grpc',
      endpoint: `127.0.0.1:${grpcServer.port}`,
      insecure: true,
      batchSize: 1,
      flushIntervalMs: 60_000,
      maxRetries: 0,
    },
    generationSanitizer: createSecretRedactionSanitizer({}, {}),
  });

  try {
    await record(client);
    await client.flush();
  } finally {
    await client.shutdown();
    await stopGRPCServer(grpcServer.server);
  }

  assert.ok(received.length > 0);
  return combineExports(received.map(splitGRPCGeneration));
}

function combineExports(parts) {
  return {
    normalized: parts.map((part) => part.normalized).join('\n'),
    artifacts: parts.map((part) => part.artifacts).join('\n'),
  };
}

function splitHTTPExport(body) {
  const payload = JSON.parse(body);
  return combineExports((payload.generations ?? []).map(splitHTTPGeneration));
}

function splitHTTPGeneration(generation) {
  const { raw_artifacts: rawArtifacts, ...rest } = generation;
  return {
    normalized: readableValue(rest, DECODED_HTTP_KEYS),
    artifacts: (rawArtifacts ?? []).map((artifact) => decodeBase64(artifact?.payload)).join('\n'),
  };
}

function splitGRPCGeneration(generation) {
  const { rawArtifacts, ...rest } = generation;
  return {
    normalized: readableValue(rest),
    artifacts: (rawArtifacts ?? []).map((artifact) => utf8Bytes(artifact?.payload)).join('\n'),
  };
}

function decodeBase64(value) {
  if (typeof value !== 'string' || value.length === 0) {
    return '';
  }
  return Buffer.from(value, 'base64').toString('utf8');
}

function utf8Bytes(value) {
  if (typeof value === 'string') {
    return value;
  }
  if (Buffer.isBuffer(value) || value instanceof Uint8Array) {
    return Buffer.from(value).toString('utf8');
  }
  if (value && typeof value === 'object' && value.type === 'Buffer' && Array.isArray(value.data)) {
    return Buffer.from(value.data).toString('utf8');
  }
  return '';
}

function readableValue(value, decodeKeys) {
  if (typeof value === 'string') {
    return value;
  }
  if (Buffer.isBuffer(value) || value instanceof Uint8Array) {
    return Buffer.from(value).toString('utf8');
  }
  if (Array.isArray(value)) {
    return value.map((entry) => readableValue(entry, decodeKeys)).join('\n');
  }
  if (value === null || typeof value !== 'object') {
    return '';
  }

  const parts = [];
  for (const [key, entry] of Object.entries(value)) {
    if (typeof entry === 'string' && decodeKeys?.has(key)) {
      parts.push(entry);
      parts.push(Buffer.from(entry, 'base64').toString('utf8'));
      continue;
    }
    parts.push(readableValue(entry, decodeKeys));
  }
  return parts.join('\n');
}

function listen(server) {
  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      server.off('error', reject);
      resolve();
    });
  });
}

function close(server) {
  return new Promise((resolve, reject) => {
    server.close((error) => {
      if (error) {
        reject(error);
        return;
      }
      resolve();
    });
  });
}

async function startGRPCServer(onRequest) {
  const packageDefinition = await protoLoader.load(protoPath, {
    keepCase: false,
    longs: String,
    enums: String,
    defaults: false,
    oneofs: true,
  });
  const loaded = grpc.loadPackageDefinition(packageDefinition);
  const generationService = loaded.agento11y.v1.GenerationIngestService;
  const server = new grpc.Server();
  server.addService(generationService.service, {
    ExportGenerations(call, callback) {
      onRequest(call.request);
      callback(null, {
        results: (call.request.generations ?? []).map((generation) => ({
          generationId: generation.id,
          accepted: true,
        })),
      });
    },
  });

  const port = await new Promise((resolve, reject) => {
    server.bindAsync('127.0.0.1:0', grpc.ServerCredentials.createInsecure(), (error, boundPort) => {
      if (error) {
        reject(error);
        return;
      }
      resolve(boundPort);
    });
  });
  return { server, port };
}

function stopGRPCServer(server) {
  return new Promise((resolve) => {
    server.tryShutdown(() => {
      resolve();
    });
  });
}
