import http from 'k6/http';
import exec from 'k6/execution';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const TARGET_URL = (__ENV.TARGET_URL || 'http://127.0.0.1:8080').replace(/\/+$/, '');
const CANARY_MODE = (__ENV.CANARY_MODE || 'auto').trim();
const PROBE_RATE = parseInt(__ENV.PROBE_RATE || '8', 10);
const PROBE_DURATION = __ENV.PROBE_DURATION || '10m';
const PROBE_PREALLOC_VUS = parseInt(__ENV.PROBE_PREALLOC_VUS || '4', 10);
const PROBE_MAX_VUS = parseInt(__ENV.PROBE_MAX_VUS || '16', 10);
const SUMMARY_OUT = __ENV.SUMMARY_OUT || 'k6_probe.json';

const totalProbeReqs = new Counter('probe_total_requests');
const non2xxResponses = new Counter('non_2xx_responses');
const connectionErrors = new Counter('connection_errors');

export const options = {
  discardResponseBodies: true,
  scenarios: {
    availability_probe: {
      executor: 'constant-arrival-rate',
      rate: PROBE_RATE,
      timeUnit: '1s',
      duration: PROBE_DURATION,
      preAllocatedVUs: PROBE_PREALLOC_VUS,
      maxVUs: PROBE_MAX_VUS,
      gracefulStop: '2s',
    },
  },
  thresholds: {
    non_2xx_responses: ['count==0'],
    connection_errors: ['count==0'],
  },
};

export default function () {
  const iter = exec.scenario.iterationInTest;
  const isHealth = iter % 2 === 0;
  const endpoint = isHealth ? '/health' : '/api/timeline?limit=20';

  const res = http.get(`${TARGET_URL}${endpoint}`, {
    headers: {
      'X-Canary': CANARY_MODE,
    },
    tags: {
      op: isHealth ? 'probe_health' : 'probe_timeline',
    },
    timeout: '5s',
  });

  totalProbeReqs.add(1);

  if (res.status === 0) {
    connectionErrors.add(1);
    non2xxResponses.add(1);
  } else if (res.status < 200 || res.status >= 300) {
    connectionErrors.add(0);
    non2xxResponses.add(1);
  } else {
    connectionErrors.add(0);
    non2xxResponses.add(0);
  }

  check(res, {
    'probe status is 2xx': (r) => r.status >= 200 && r.status < 300,
  });
}

export function handleSummary(data) {
  const getCount = (name) =>
    (data.metrics[name] && data.metrics[name].values && data.metrics[name].values.count) || 0;

  const total = getCount('probe_total_requests');
  const non2xx = getCount('non_2xx_responses');
  const connErr = getCount('connection_errors');
  const passed = total > 0 && non2xx === 0 && connErr === 0;

  const summary = {
    target_url: TARGET_URL,
    canary_mode: CANARY_MODE,
    rate_rps: PROBE_RATE,
    total_requests: total,
    non_2xx_responses: non2xx,
    connection_errors: connErr,
    zero_downtime_passed: passed,
  };

  const textReport = [
    '',
    '=== Chirp Availability Probe Summary ===',
    `Total requests      : ${total}`,
    `Non-2xx responses   : ${non2xx}`,
    `Connection errors   : ${connErr}`,
    `Zero-downtime check : ${passed ? 'PASS' : 'FAIL'}`,
    `JSON written to     : ${SUMMARY_OUT}`,
    '',
  ].join('\n');

  return {
    stdout: textReport,
    [SUMMARY_OUT]: JSON.stringify(summary, null, 2),
  };
}
