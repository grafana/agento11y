import assert from 'node:assert/strict';
import test from 'node:test';
import { trace } from '@opentelemetry/api';
import { BasicTracerProvider, InMemorySpanExporter, SimpleSpanProcessor } from '@opentelemetry/sdk-trace-base';
import { Agento11yClient, createSecretRedactionSanitizer, defaultConfig, openai } from '../.test-dist/index.js';

const spanAttrToolCallArguments = 'gen_ai.tool.call.arguments';
const spanAttrToolCallResult = 'gen_ai.tool.call.result';

// Obvious placeholder. It matches the tier-1 grafana cloud token pattern and is
// not a credential.
function placeholderToken() {
  return `glc_${'a'.repeat(24)}`;
}

// Hide the first code unit of each copy of `token` as a JSON unicode escape so
// the raw text no longer matches the tier-1 pattern. JSON.parse restores it.
function escapeTokenInJson(jsonText, token) {
  let text = jsonText;
  let from = 0;
  while (from < text.length) {
    const at = text.indexOf(token, from);
    if (at < 0) {
      break;
    }
    const hex = text.charCodeAt(at).toString(16).padStart(4, '0');
    text = `${text.slice(0, at)}\\u${hex}${text.slice(at + 1)}`;
    from = at + 6;
  }
  return text;
}

function toolPayload(token) {
  return {
    count: 42,
    note: token,
    extra: [token],
    nested: { value: `prefix ${token} suffix` },
  };
}

function escapedToolJson(token) {
  const compact = escapeTokenInJson(JSON.stringify(toolPayload(token)), token);
  const spaced = escapeTokenInJson(JSON.stringify(toolPayload(token), null, 2), token);
  assert.deepEqual(JSON.parse(compact), toolPayload(token));
  assert.deepEqual(JSON.parse(spaced), toolPayload(token));
  assert.equal(compact.includes(token), false);
  assert.equal(spaced.includes(token), false);
  return { compact, spaced };
}

function decodedStrings(value, out = []) {
  if (typeof value === 'string') {
    out.push(value);
    return out;
  }
  if (Array.isArray(value)) {
    for (const entry of value) {
      decodedStrings(entry, out);
    }
    return out;
  }
  if (value !== null && typeof value === 'object') {
    for (const entry of Object.values(value)) {
      decodedStrings(entry, out);
    }
  }
  return out;
}

function assertParsedJsonOmitsToken(raw, token) {
  assert.equal(typeof raw, 'string');
  assert.equal(raw.length > 0, true);
  const parsed = JSON.parse(raw);
  if (!parsed.properties) assert.equal(parsed.count, 42);
  for (const decoded of decodedStrings(parsed)) {
    assert.equal(decoded.includes(token), false, decoded);
  }
  assert.match(raw, /\[REDACTED:/);
}

function embeddedCallArgument(content) {
  const open = content.indexOf('(');
  const close = content.lastIndexOf(')');
  if (open < 0 || close <= open) {
    return undefined;
  }
  try {
    return JSON.parse(content.slice(open + 1, close));
  } catch {
    return undefined;
  }
}

function sanitizeCall(inputJSON) {
  const sanitize = createSecretRedactionSanitizer();
  return sanitize({
    input: [{ role: 'assistant', parts: [{ type: 'tool_call', toolCall: { name: 'lookup', inputJSON } }] }],
  }).input[0].parts[0].toolCall.inputJSON;
}

test('tool JSON preserves duplicate keys, numeric spelling and the string wrapper', () => {
  const hidden = escapeTokenInJson(placeholderToken(), placeholderToken());
  const raw = `{"n":9007199254740993,"n":1.0e99,"${hidden}":["${hidden}"],"p\\u0061ssword":"a\\"b"}`;
  const expected =
    '{"n":9007199254740993,"n":1.0e99,"[REDACTED:grafana-cloud-token]":["[REDACTED:grafana-cloud-token]"],"p\\u0061ssword":"[REDACTED:json-secret-field]"}';
  assert.equal(sanitizeCall(raw), expected);
  assert.equal(JSON.parse(sanitizeCall(JSON.stringify(raw))), expected);
  assert.equal(sanitizeCall(`{} trailing ${placeholderToken()}`), '{} trailing [REDACTED:grafana-cloud-token]');
});

test('a processing failure after JSON validation drops the whole payload', (t) => {
  const parse = JSON.parse;
  t.mock.method(JSON, 'parse', (text) => {
    if (text === '"note"') throw new SyntaxError('token decode failed');
    return parse(text);
  });
  assert.equal(sanitizeCall('{"note":"private"}'), '[REDACTED:json-secret-field]');
});

class CapturingExporter {
  requests = [];

  async exportGenerations(request) {
    this.requests.push(structuredClone(request));
    return {
      results: request.generations.map((generation) => ({
        generationId: generation.id,
        accepted: true,
      })),
    };
  }
}

function newClient(generationExporter, tracer, generationSanitizer = createSecretRedactionSanitizer()) {
  const defaults = defaultConfig();
  return new Agento11yClient({
    tracer,
    generationExport: {
      ...defaults.generationExport,
      batchSize: 1,
      flushIntervalMs: 60_000,
      maxRetries: 1,
      initialBackoffMs: 1,
      maxBackoffMs: 1,
    },
    generationExporter,
    generationSanitizer,
  });
}

test('openai chat completions export unicode-escaped tool JSON without the decoded token', async () => {
  const token = placeholderToken();
  const { compact, spaced } = escapedToolJson(token);
  const plain = JSON.stringify(toolPayload(token));
  const exporter = new CapturingExporter();
  const client = newClient(exporter, trace.getTracer('agento11y-json-unicode'));

  try {
    await openai.chat.completions.create(
      client,
      {
        model: 'gpt-5',
        messages: [
          { role: 'user', content: 'look this up' },
          {
            role: 'assistant',
            tool_calls: [
              {
                id: 'call-prior',
                type: 'function',
                function: { name: 'lookup', arguments: spaced },
              },
            ],
          },
          { role: 'tool', tool_call_id: 'call-prior', name: 'lookup', content: compact },
          {
            role: 'tool',
            tool_call_id: 'call-blocks',
            name: 'lookup',
            content: [
              { type: 'text', text: compact },
              { type: 'text', text: 'done' },
            ],
          },
        ],
      },
      async () => ({
        id: 'resp-unicode',
        model: 'gpt-5',
        choices: [
          {
            index: 0,
            finish_reason: 'tool_calls',
            message: {
              role: 'assistant',
              tool_calls: [
                {
                  id: 'call-now',
                  type: 'function',
                  function: { name: 'lookup', arguments: compact },
                },
              ],
            },
          },
        ],
        created: 0,
        object: 'chat.completion',
      }),
    );
    await client.flush();

    const generation = exporter.requests[0].generations[0];
    const priorCall = generation.input.find((message) => message.role === 'assistant').parts[0].toolCall.inputJSON;
    const priorResult = generation.input.find((message) => message.role === 'tool').parts[0].toolResult;
    const outputCall = generation.output[0].parts.find((part) => part.type === 'tool_call').toolCall;

    const blocks = generation.input.filter((message) => message.role === 'tool')[1];
    const result = blocks.parts[0].toolResult;
    const [first, second] = JSON.parse(result.contentJSON);
    assertParsedJsonOmitsToken(first.text, token);
    assert.equal(second.text, 'done');
    assert.equal(result.content, `${first.text}\ndone`);
    assert.equal(blocks.content, result.content);
    assertParsedJsonOmitsToken(priorCall, token);
    assertParsedJsonOmitsToken(priorResult.content, token);
    assertParsedJsonOmitsToken(JSON.parse(priorResult.contentJSON), token);
    assertParsedJsonOmitsToken(generation.input.find((message) => message.role === 'tool').content, token);
    assertParsedJsonOmitsToken(outputCall.inputJSON, token);
    const outputText = generation.output[0].content ?? '';
    const embedded = embeddedCallArgument(outputText);
    assert.deepEqual(embedded, JSON.parse(outputCall.inputJSON));
    if (embedded !== undefined) {
      for (const decoded of decodedStrings(embedded)) {
        assert.equal(decoded.includes(token), false, decoded);
      }
    }
    assert.match(outputText, /\[REDACTED:/);

    // The same provider shape without an escape is redacted, so this test is
    // wired to the sanitizer rather than to an empty export.
    const plainExporter = new CapturingExporter();
    const plainClient = newClient(plainExporter, trace.getTracer('agento11y-json-unicode-plain'));
    try {
      await openai.chat.completions.create(
        plainClient,
        { model: 'gpt-5', messages: [{ role: 'user', content: 'look this up' }] },
        async () => ({
          id: 'resp-plain',
          model: 'gpt-5',
          choices: [
            {
              index: 0,
              finish_reason: 'tool_calls',
              message: {
                role: 'assistant',
                tool_calls: [
                  {
                    id: 'call-plain',
                    type: 'function',
                    function: { name: 'lookup', arguments: plain },
                  },
                ],
              },
            },
          ],
          created: 0,
          object: 'chat.completion',
        }),
      );
      await plainClient.flush();
      const plainCall = plainExporter.requests[0].generations[0].output[0].parts.find(
        (part) => part.type === 'tool_call',
      ).toolCall.inputJSON;
      assertParsedJsonOmitsToken(plainCall, token);
    } finally {
      await plainClient.shutdown();
    }
  } finally {
    await client.shutdown();
  }
});

test('Responses copies sanitized call arguments into assistant content', async () => {
  const exporter = new CapturingExporter();
  const client = newClient(exporter, trace.getTracer('responses'));
  const token = placeholderToken();
  const { compact } = escapedToolJson(token);
  try {
    await openai.responses.create(client, { model: 'gpt-5', input: 'lookup' }, async () => ({
      id: 'resp',
      model: 'gpt-5',
      object: 'response',
      status: 'completed',
      output: [{ type: 'function_call', name: 'lookup', call_id: 'a', arguments: compact }],
    }));
    await client.flush();
    const [message] = exporter.requests[0].generations[0].output;
    const args = message.parts[0].toolCall.inputJSON;
    assertParsedJsonOmitsToken(args, token);
    assert.equal(message.content, `lookup(${args})`);
  } finally {
    await client.shutdown();
  }
});

test('only exact call renderings are rebuilt, preserving order and independent prose', () => {
  const { compact, spaced } = escapedToolJson(placeholderToken());
  const parts = [compact, spaced].map((inputJSON, i) => ({
    type: 'tool_call',
    toolCall: { name: `f${i}`, inputJSON },
  }));
  const rendered = `f0(${compact})\nf1(${spaced})`;
  const prose = `DATABASE_PASSWORD=keep ${placeholderToken()}`;
  const schema = escapeTokenInJson(
    JSON.stringify({ [placeholderToken()]: placeholderToken() }, null, 2),
    placeholderToken(),
  );
  const result = createSecretRedactionSanitizer()({
    tools: [{ name: 'f0', inputSchemaJSON: schema }],
    output: [rendered, prose].map((content) => ({ role: 'assistant', content, parts })),
  });
  assert.equal(result.output[0].content, `f0(${sanitizeCall(compact)})\nf1(${sanitizeCall(spaced)})`);
  assert.equal(result.output[1].content, 'DATABASE_PASSWORD=keep [REDACTED:grafana-cloud-token]');
  assert.equal(
    result.tools[0].inputSchemaJSON,
    '{\n  "[REDACTED:grafana-cloud-token]": "[REDACTED:grafana-cloud-token]"\n}',
  );
});

test('generation export redacts unicode-escaped tool JSON fields and keeps the raw-text fallback', async () => {
  const token = placeholderToken();
  const { compact, spaced } = escapedToolJson(token);
  const plain = JSON.stringify(toolPayload(token));
  const schema = escapeTokenInJson(
    JSON.stringify({ type: 'object', properties: { note: { description: token } } }),
    token,
  );
  assert.equal(JSON.parse(schema).properties.note.description, token);

  const exporter = new CapturingExporter();
  const client = newClient(exporter, trace.getTracer('agento11y-json-unicode-direct'));

  try {
    const recorder = client.startGeneration({
      model: { provider: 'openai', name: 'gpt-5' },
      tools: [{ name: 'lookup', type: 'function', inputSchemaJSON: schema }],
    });
    recorder.setResult({
      input: [
        {
          role: 'assistant',
          parts: [{ type: 'tool_call', toolCall: { id: 'prior', name: 'lookup', inputJSON: spaced } }],
        },
        {
          role: 'tool',
          parts: [
            {
              type: 'tool_result',
              toolResult: { toolCallId: 'prior', name: 'lookup', content: spaced, contentJSON: spaced },
            },
          ],
        },
      ],
      output: [
        {
          role: 'assistant',
          parts: [
            { type: 'tool_call', toolCall: { id: 'call-1', name: 'lookup', inputJSON: compact } },
            { type: 'tool_call', toolCall: { id: 'call-plain', name: 'lookup', inputJSON: plain } },
            {
              type: 'tool_call',
              toolCall: { id: 'call-text', name: 'lookup', inputJSON: `not json ${token}` },
            },
          ],
        },
        {
          role: 'tool',
          parts: [
            {
              type: 'tool_result',
              toolResult: { toolCallId: 'call-1', name: 'lookup', content: compact, contentJSON: compact },
            },
          ],
        },
      ],
    });
    recorder.end();
    await client.flush();

    const generation = exporter.requests[0].generations[0];
    assertParsedJsonOmitsToken(generation.input[0].parts[0].toolCall.inputJSON, token);
    assertParsedJsonOmitsToken(generation.input[1].parts[0].toolResult.content, token);
    assertParsedJsonOmitsToken(generation.input[1].parts[0].toolResult.contentJSON, token);
    assertParsedJsonOmitsToken(generation.output[0].parts[0].toolCall.inputJSON, token);
    assertParsedJsonOmitsToken(generation.output[0].parts[1].toolCall.inputJSON, token);
    assert.equal(generation.output[0].parts[2].toolCall.inputJSON.includes(token), false);
    assert.match(generation.output[0].parts[2].toolCall.inputJSON, /\[REDACTED:grafana-cloud-token\]/);
    assertParsedJsonOmitsToken(generation.output[1].parts[0].toolResult.content, token);
    assertParsedJsonOmitsToken(generation.output[1].parts[0].toolResult.contentJSON, token);
    assertParsedJsonOmitsToken(generation.tools[0].inputSchemaJSON, token);
  } finally {
    await client.shutdown();
  }
});

test('tool span attributes redact unicode-escaped argument and result JSON', async () => {
  const token = placeholderToken();
  const { compact } = escapedToolJson(token);
  const spanExporter = new InMemorySpanExporter();
  const provider = new BasicTracerProvider({
    spanProcessors: [new SimpleSpanProcessor(spanExporter)],
  });
  const client = newClient(new CapturingExporter(), provider.getTracer('agento11y-json-unicode-tool'));

  try {
    const recorder = client.startToolExecution({
      toolName: 'lookup',
      toolCallId: 'call-1',
      includeContent: true,
      contentCapture: 'full',
    });
    recorder.setResult({ arguments: compact, result: compact });
    recorder.end();

    const spans = spanExporter.getFinishedSpans();
    assert.equal(spans.length, 1);
    assertParsedJsonOmitsToken(spans[0].attributes[spanAttrToolCallArguments], token);
    assertParsedJsonOmitsToken(spans[0].attributes[spanAttrToolCallResult], token);
  } finally {
    await client.shutdown();
    await provider.shutdown();
  }
});
