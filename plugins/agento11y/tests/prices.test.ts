import { describe, expect, it } from 'vitest';
import {
  canonicalizePriceModel,
  conversationCost,
  conversationCostByModel,
  conversationCostEstimateByModel,
  formatCostEstimate,
  liveModelCost,
  modelTokenRates,
  sumTokenBuckets,
  tokenBucketCosts,
  tokenPointCost,
} from '../internal/local/web/src/formatters';
import type { ModelPrices, TokenBuckets, TokenUsagePoint } from '../internal/local/web/src/types';

// Cursor records a turn under an id of its own, with the reasoning effort
// and the speed tier appended. models.dev prices the vendor model, so the id
// has to be canonicalized before the lookup or the turn prices to nothing.

const prices: ModelPrices = {
  'grok-4.6': { input: 2, output: 6, cache_read: 0.5 },
  'grok-4.7': { input: 2, output: 6, cache_read: 0.5 },
};

const buckets: TokenBuckets = { fresh_input: 1e6, output: 0, cache_read: 0, cache_write: 0, reasoning: 0 };

describe('canonicalizePriceModel', () => {
  it('strips the effort and speed suffixes off a Cursor Grok id', () => {
    expect(canonicalizePriceModel('cursor-grok-4.6-high-fast')).toBe('grok-4.6');
    expect(canonicalizePriceModel('cursor-grok-4.6-xhigh-fast')).toBe('grok-4.6');
    expect(canonicalizePriceModel('cursor-grok-4.6-xhigh')).toBe('grok-4.6');
    expect(canonicalizePriceModel('cursor-grok-4.5-medium')).toBe('grok-4.5');
    expect(canonicalizePriceModel('grok-4.7-high')).toBe('grok-4.7');
    expect(canonicalizePriceModel('grok-4.7-medium')).toBe('grok-4.7');
    expect(canonicalizePriceModel('grok-4.7-high-fast')).toBe('grok-4.7');
    expect(canonicalizePriceModel('grok-4.7-medium-fast')).toBe('grok-4.7');
  });

  it('strips the effort suffix off any versioned Cursor id', () => {
    expect(canonicalizePriceModel('gpt-6.2-sol-medium')).toBe('gpt-6.2-sol');
    expect(canonicalizePriceModel('gpt-5.6-sol-xhigh')).toBe('gpt-5.6-sol');
    expect(canonicalizePriceModel('gpt-6.2-astra-high-fast')).toBe('gpt-6.2-astra');
    expect(canonicalizePriceModel('gemini-4-neon-high')).toBe('gemini-4-neon');
    expect(canonicalizePriceModel('muse-wonder-1.0-high')).toBe('muse-wonder-1.0');
    expect(canonicalizePriceModel('claude-opus-5-5-high')).toBe('claude-opus-5-5');
  });

  it('leaves every other id alone', () => {
    expect(canonicalizePriceModel('gpt-6.2-sol')).toBe('gpt-6.2-sol');
    expect(canonicalizePriceModel('gpt-6.2-sol-healthcare')).toBe('gpt-6.2-sol-healthcare');
    expect(canonicalizePriceModel('gpt-5.6-sol-pro')).toBe('gpt-5.6-sol-pro');
    expect(canonicalizePriceModel('gpt-5-cursor')).toBe('gpt-5-cursor');
    expect(canonicalizePriceModel('claude-opus-5-5-fast')).toBe('claude-opus-5-5-fast');
    expect(canonicalizePriceModel('mistral-medium')).toBe('mistral-medium');
    expect(canonicalizePriceModel('claw-high')).toBe('claw-high');
    expect(canonicalizePriceModel('cursor-composer-2.5-fast')).toBe('cursor-composer-2.5-fast');
    expect(canonicalizePriceModel('grok-4.6')).toBe('grok-4.6');
    expect(canonicalizePriceModel('grok-4.7')).toBe('grok-4.7');
    expect(canonicalizePriceModel('grok-4.1-fast')).toBe('grok-4.1-fast');
    expect(canonicalizePriceModel('claude-opus-4-8')).toBe('claude-opus-4-8');
    expect(canonicalizePriceModel('composer-2.5-fast')).toBe('composer-2.5-fast');
  });
});

describe('liveModelCost', () => {
  it('falls back to the canonical id when the recorded one is not in the catalog', () => {
    expect(liveModelCost(prices, 'grok-4.6')).toEqual(prices['grok-4.6']);
    expect(liveModelCost(prices, 'cursor-grok-4.6-high-fast')).toEqual(prices['grok-4.6']);
    expect(liveModelCost(prices, 'cursor-grok-4.6-xhigh-fast')).toEqual(prices['grok-4.6']);
    expect(liveModelCost(prices, 'grok-4.7-high')).toEqual(prices['grok-4.7']);
    expect(liveModelCost(prices, 'grok-4.7-medium')).toEqual(prices['grok-4.7']);
  });

  it('prefers an exact catalog id that ends in a tier word', () => {
    const tiered: ModelPrices = {
      'o3-mini-high': { input: 9, output: 9 },
      'o3-mini': { input: 1, output: 4 },
    };
    expect(liveModelCost(tiered, 'o3-mini-high')).toEqual(tiered['o3-mini-high']);
  });

  it('returns null when the canonical id is not priced either', () => {
    expect(liveModelCost(prices, 'cursor-grok-4.5-high-fast')).toBeNull();
  });
});

describe('conversationCost', () => {
  it('prices a Cursor Grok conversation at the xAI rate', () => {
    expect(conversationCost({ models: ['grok-4.6'], token_buckets: buckets }, prices)).toBe(2);
    expect(conversationCost({ models: ['cursor-grok-4.6-high-fast'], token_buckets: buckets }, prices)).toBe(2);
    expect(conversationCost({ models: ['grok-4.7-high'], token_buckets: buckets }, prices)).toBe(2);
  });

  it('prices a Cursor GPT effort slug at the bare model rate', () => {
    const gptPrices: ModelPrices = { 'gpt-6.2-sol': { input: 2, output: 10, cache_read: 0.1 } };
    expect(liveModelCost(gptPrices, 'gpt-6.2-sol-medium')).toEqual(gptPrices['gpt-6.2-sol']);
    expect(conversationCost({ models: ['gpt-6.2-sol-medium'], token_buckets: buckets }, gptPrices)).toBe(2);
  });

  it('reports no cost when the catalog is empty', () => {
    expect(conversationCost({ models: ['cursor-grok-4.6-high-fast'], token_buckets: buckets }, {})).toBeNull();
  });
});

describe('per-model conversation cost', () => {
  it('prices each model bucket at that model rate', () => {
    const mixedPrices: ModelPrices = {
      'model-a': { input: 2, output: 4 },
      'model-b': { input: 3, output: 9 },
    };
    const empty: TokenBuckets = { fresh_input: 0, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 };
    expect(
      conversationCostByModel(
        {
          models: ['model-a', 'model-b'],
          token_buckets: { ...empty, fresh_input: 3e6 },
          token_buckets_by_model: {
            'model-a': { ...empty, fresh_input: 1e6 },
            'model-b': { ...empty, fresh_input: 2e6 },
          },
        },
        mixedPrices,
      ),
    ).toBe(8);
  });

  it('differs from whole-conversation pricing when the cheaper model sorts first', () => {
    const mixedPrices: ModelPrices = {
      'a-cheap': { input: 1, output: 1 },
      'z-pricey': { input: 100, output: 100 },
    };
    const empty: TokenBuckets = { fresh_input: 0, cache_read: 0, cache_write: 0, output: 0, reasoning: 0 };
    const conversation = {
      models: ['a-cheap', 'z-pricey'],
      token_buckets: { ...empty, fresh_input: 2e6 },
      token_buckets_by_model: {
        'a-cheap': { ...empty, fresh_input: 1e6 },
        'z-pricey': { ...empty, fresh_input: 1e6 },
      },
    };
    expect(conversationCost(conversation, mixedPrices)).toBe(2);
    expect(conversationCostByModel(conversation, mixedPrices)).toBe(101);
  });

  it('falls back to the conversation model for an older daemon', () => {
    const conversation = { models: ['grok-4.6'], token_buckets: buckets };
    expect(conversationCostByModel(conversation, prices)).toBe(conversationCost(conversation, prices));
  });

  it('marks a mixed priced and unpriced subtotal as incomplete', () => {
    expect(
      conversationCostEstimateByModel(
        {
          token_buckets: buckets,
          token_buckets_by_model: {
            'grok-4.6': buckets,
            unknown: buckets,
          },
        },
        prices,
      ),
    ).toEqual({ value: 2, complete: false });
  });

  it.each([
    ['an unknown model', { unknown: buckets }],
    ['unlabeled usage', { '': buckets }],
  ])('reports an unknown estimate for %s', (_name, token_buckets_by_model) => {
    expect(conversationCostEstimateByModel({ token_buckets: buckets, token_buckets_by_model }, prices)).toEqual({
      value: null,
      complete: false,
    });
  });

  it('keeps zero usage compatible across daemon schemas', () => {
    const zero = { ...buckets, fresh_input: 0 };
    const legacy = { models: ['grok-4.6'], token_buckets: zero };
    const split = {
      ...legacy,
      token_buckets_by_model: { 'grok-4.6': zero },
    };
    expect(conversationCostEstimateByModel(legacy, prices)).toEqual({ value: 0, complete: true });
    expect(conversationCostEstimateByModel(split, prices)).toEqual({ value: 0, complete: true });
  });

  it('rejects a positive aggregate whose model buckets are empty', () => {
    expect(
      conversationCostEstimateByModel(
        {
          models: ['grok-4.6'],
          token_buckets: buckets,
          token_buckets_by_model: { 'grok-4.6': { ...buckets, fresh_input: 0 } },
        },
        prices,
      ),
    ).toEqual({ value: null, complete: false });
  });

  it('keeps a zero-priced model complete', () => {
    expect(
      conversationCostEstimateByModel(
        {
          token_buckets: buckets,
          token_buckets_by_model: { free: buckets },
        },
        { free: { input: 0, output: 0 } },
      ),
    ).toEqual({ value: 0, complete: true });
  });
});

describe('formatCostEstimate', () => {
  it.each([
    [{ value: 0.003, complete: true }, '<$0.01'],
    [{ value: 1.5, complete: false }, '≥$1.50'],
    [{ value: 0.0003, complete: false }, '≥$0.0003'],
    [{ value: 0.00003, complete: false }, '≥$0'],
    [{ value: 0, complete: false }, '≥$0'],
    [{ value: 0.00996, complete: false }, '≥$0.0099'],
    [{ value: 0.016, complete: false }, '≥$0.01'],
    [{ value: 0.29, complete: false }, '≥$0.29'],
    [{ value: 1.666, complete: false }, '≥$1.66'],
    [{ value: 1999.96, complete: false }, '≥$1.9k'],
  ])('formats %o as %s', (estimate, expected) => {
    expect(formatCostEstimate(estimate)).toBe(expected);
  });
});

describe('tokenPointCost', () => {
  const point: TokenUsagePoint = { t: '2026-08-20T12:00:00Z', model: 'grok-4.6', calls: 1, ...buckets };

  it('prices the point model', () => {
    expect(tokenPointCost(point, prices)).toBe(2);
  });

  it('reports no cost when the point has no model', () => {
    const { model: _, ...withoutModel } = point;
    expect(tokenPointCost(withoutModel, prices)).toBeNull();
  });
});

describe('per-bucket rates', () => {
  const all: TokenBuckets = { fresh_input: 1e6, cache_read: 1e6, cache_write: 1e6, output: 1e6, reasoning: 1e6 };

  it('takes catalog rates and prices reasoning at the output rate', () => {
    const rates = modelTokenRates('costly', { costly: { input: 10, output: 20, cache_read: 1, cache_write: 12.5 } });
    expect(rates).toEqual({ fresh_input: 10, cache_read: 1, cache_write: 12.5, output: 20, reasoning: 20 });
    expect(tokenBucketCosts(all, rates as TokenBuckets)).toEqual(rates);
  });

  it('derives missing catalog cache and output rates from the input rate', () => {
    expect(modelTokenRates('cursor-grok-4.6-high-fast', { 'grok-4.6': { input: 2 } })).toEqual({
      fresh_input: 2,
      cache_read: 0.2,
      cache_write: 2.5,
      output: 2,
      reasoning: 2,
    });
  });

  it('falls back to the bundled table without a catalog and finds nothing for unknown models', () => {
    const rates = modelTokenRates('claude-sonnet-4-5', null);
    expect(rates).toMatchObject({ fresh_input: 3, cache_write: 3.75, output: 15, reasoning: 15 });
    expect(rates?.cache_read).toBeCloseTo(0.3);
    expect(modelTokenRates('mystery-model', null)).toBeNull();
    expect(modelTokenRates(undefined, {})).toBeNull();
  });

  it('prices a catalog entry without an input rate to NaN', () => {
    const rates = modelTokenRates('broken', { broken: { output: 3 } });
    expect(rates && Number.isNaN(rates.fresh_input)).toBe(true);
  });

  it('keeps conversationCost equal to the sum of its bucket costs', () => {
    const catalog: ModelPrices = { costly: { input: 10, output: 20, cache_read: 1, cache_write: 12.5 } };
    const usage: TokenBuckets = {
      fresh_input: 1000,
      cache_read: 20_000,
      cache_write: 3000,
      output: 400,
      reasoning: 50,
    };
    const costs = tokenBucketCosts(usage, modelTokenRates('costly', catalog) as TokenBuckets);
    expect(costs).toEqual({
      fresh_input: 0.01,
      cache_read: 0.02,
      cache_write: 0.0375,
      output: 0.008,
      reasoning: 0.001,
    });
    expect(conversationCost({ models: ['costly'], token_buckets: usage }, catalog)).toBe(sumTokenBuckets(costs));
  });
});
