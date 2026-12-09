import http from 'k6/http';
import exec from 'k6/execution';
import { check } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';

const TARGET_URL = (__ENV.TARGET_URL || 'http://127.0.0.1:8080').replace(/\/+$/, '');
const CANARY_MODE = (__ENV.CANARY_MODE || 'never').trim();
const BENCH_RATE = parseInt(__ENV.BENCH_RATE || '160', 10);
const BENCH_VUS = parseInt(__ENV.BENCH_VUS || '50', 10);
const BENCH_WARMUP = __ENV.BENCH_WARMUP || '5s';
const BENCH_DURATION = __ENV.BENCH_DURATION || '15s';
const BENCH_RAMPDOWN = __ENV.BENCH_RAMPDOWN || '2s';
const BENCH_MIN_REQUESTS = parseInt(__ENV.BENCH_MIN_REQUESTS || '1000', 10);
const SUMMARY_OUT = __ENV.SUMMARY_OUT || 'k6_summary.json';

function defaultMeasureStart(warmup) {
  const match = /^(\d+(?:\.\d+)?)s$/.exec(warmup.trim());
  if (match) {
    return `${parseFloat(match[1]) + 1}s`;
  }
  return '6s';
}

const BENCH_MEASURE_START = __ENV.BENCH_MEASURE_START || defaultMeasureStart(BENCH_WARMUP);

if (!['never', 'always', 'auto'].includes(CANARY_MODE)) {
  throw new Error(`Invalid CANARY_MODE="${CANARY_MODE}" (expected never | always | auto)`);
}

const SEARCH_TERMS = [
  'linux',
  'formula',
  'golang',
  'postgres',
  'docker',
  'ansible',
  'nginx',
  'kernel',
  'python',
  'wayland',
];

const measureTotalReqs = new Counter('measure_total_requests');
const measureTotalErrors = new Rate('measure_error_rate');

const opMetrics = {
  timeline: {
    duration: new Trend('op_timeline_duration', true),
    errors: new Rate('op_timeline_error_rate'),
    count: new Counter('op_timeline_requests'),
  },
  search: {
    duration: new Trend('op_search_duration', true),
    errors: new Rate('op_search_error_rate'),
    count: new Counter('op_search_requests'),
  },
  post: {
    duration: new Trend('op_post_duration', true),
    errors: new Rate('op_post_error_rate'),
    count: new Counter('op_post_requests'),
  },
};

export const options = {
  discardResponseBodies: true,
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(1)', 'p(95)', 'p(99)'],
  scenarios: {
    warmup: {
      executor: 'constant-arrival-rate',
      rate: BENCH_RATE,
      timeUnit: '1s',
      duration: BENCH_WARMUP,
      preAllocatedVUs: BENCH_VUS,
      maxVUs: BENCH_VUS * 2,
      startTime: '0s',
      gracefulStop: '1s',
    },
    measure: {
      executor: 'constant-arrival-rate',
      rate: BENCH_RATE,
      timeUnit: '1s',
      duration: BENCH_DURATION,
      preAllocatedVUs: BENCH_VUS,
      maxVUs: BENCH_VUS * 2,
      startTime: BENCH_MEASURE_START,
      gracefulStop: BENCH_RAMPDOWN,
    },
  },
  thresholds: {
    'http_req_duration{scenario:measure}': ['max>=0'],
    'http_req_duration{scenario:measure,op:timeline}': ['max>=0'],
    'http_req_duration{scenario:measure,op:search}': ['max>=0'],
    'http_req_duration{scenario:measure,op:post}': ['max>=0'],
    'http_req_failed{scenario:measure}': ['rate<=1'],
  },
};

function recordOp(op, res, ok) {
  if (exec.scenario.name !== 'measure') {
    return;
  }
  const m = opMetrics[op];
  measureTotalReqs.add(1);
  measureTotalErrors.add(!ok);
  m.count.add(1);
  m.errors.add(!ok);
  m.duration.add(res.timings.duration);
}

export default function () {
  const vu = exec.vu.idInTest;
  const iter = exec.scenario.iterationInTest;
  const bucket = iter % 100;

  const baseHeaders = {
    'X-Canary': CANARY_MODE,
  };

  if (bucket < 75) {
    const res = http.get(`${TARGET_URL}/api/timeline?limit=20`, {
      headers: baseHeaders,
      tags: { op: 'timeline' },
    });
    const ok = check(res, {
      'timeline status is 200': (r) => r.status === 200,
    });
    recordOp('timeline', res, ok);
  } else if (bucket < 95) {
    const term = SEARCH_TERMS[iter % SEARCH_TERMS.length];
    const res = http.get(`${TARGET_URL}/api/search?q=${encodeURIComponent(term)}&limit=20`, {
      headers: baseHeaders,
      tags: { op: 'search' },
    });
    const ok = check(res, {
      'search status is 200': (r) => r.status === 200,
    });
    recordOp('search', res, ok);
  } else {
    const payload = JSON.stringify({
      text: `k6 benchmark tweet vu=${vu} iter=${iter}`,
    });
    const res = http.post(`${TARGET_URL}/api/tweets`, payload, {
      headers: {
        ...baseHeaders,
        'Content-Type': 'application/json',
      },
      tags: { op: 'post' },
    });
    const ok = check(res, {
      'post status is 201': (r) => r.status === 201,
    });
    recordOp('post', res, ok);
  }
}

function extractOpSummary(data, op) {
  const countMetric = data.metrics[`op_${op}_requests`];
  const errMetric = data.metrics[`op_${op}_error_rate`];
  const durMetric = data.metrics[`op_${op}_duration`];
  const v = (durMetric && durMetric.values) || {};

  return {
    count: (countMetric && countMetric.values && countMetric.values.count) || 0,
    error_rate: (errMetric && errMetric.values && errMetric.values.rate) || 0,
    avg: v.avg || 0,
    min: v.min || 0,
    med: v.med || 0,
    max: v.max || 0,
    p1: v['p(1)'] || 0,
    p95: v['p(95)'] || 0,
    p99: v['p(99)'] || 0,
  };
}

export function handleSummary(data) {
  const totalRequests =
    (data.metrics.measure_total_requests &&
      data.metrics.measure_total_requests.values &&
      data.metrics.measure_total_requests.values.count) ||
    0;

  const errorRate =
    (data.metrics.measure_error_rate &&
      data.metrics.measure_error_rate.values &&
      data.metrics.measure_error_rate.values.rate) ||
    0;

  const ops = {
    timeline: extractOpSummary(data, 'timeline'),
    search: extractOpSummary(data, 'search'),
    post: extractOpSummary(data, 'post'),
  };

  const summary = {
    target_url: TARGET_URL,
    canary_mode: CANARY_MODE,
    rate_rps: BENCH_RATE,
    vus: BENCH_VUS,
    warmup: BENCH_WARMUP,
    measure_start: BENCH_MEASURE_START,
    duration: BENCH_DURATION,
    min_requests_required: BENCH_MIN_REQUESTS,
    total_requests: totalRequests,
    min_requests_met: totalRequests >= BENCH_MIN_REQUESTS,
    error_rate: errorRate,
    operations: ops,
  };

  const fmt = (n) => Number(n || 0).toFixed(2);
  const textReport = [
    '',
    `=== Chirp k6 Summary (CANARY_MODE=${CANARY_MODE}, rate=${BENCH_RATE} rps) ===`,
    `Total measured requests : ${totalRequests} (min required: ${BENCH_MIN_REQUESTS}, met: ${summary.min_requests_met})`,
    `Overall error rate      : ${(errorRate * 100).toFixed(3)}%`,
    `  timeline : n=${ops.timeline.count} err=${(ops.timeline.error_rate * 100).toFixed(2)}% avg=${fmt(ops.timeline.avg)}ms p95=${fmt(ops.timeline.p95)}ms p99=${fmt(ops.timeline.p99)}ms`,
    `  search   : n=${ops.search.count} err=${(ops.search.error_rate * 100).toFixed(2)}% avg=${fmt(ops.search.avg)}ms p95=${fmt(ops.search.p95)}ms p99=${fmt(ops.search.p99)}ms`,
    `  post     : n=${ops.post.count} err=${(ops.post.error_rate * 100).toFixed(2)}% avg=${fmt(ops.post.avg)}ms p95=${fmt(ops.post.p95)}ms p99=${fmt(ops.post.p99)}ms`,
    `JSON written to         : ${SUMMARY_OUT}`,
    '',
  ].join('\n');

  return {
    stdout: textReport,
    [SUMMARY_OUT]: JSON.stringify(summary, null, 2),
  };
}
