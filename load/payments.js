// Payment workload: create, confirm, read. Configure with BASE_URL, VUS and DURATION.
// Run the server with a high LG_RATE_LIMIT, otherwise the limiter is what gets measured.
import http from 'k6/http';
import { check } from 'k6';
import exec from 'k6/execution';

const BASE = __ENV.BASE_URL || 'http://127.0.0.1:8080';

export const options = {
  vus: Number(__ENV.VUS || 10),
  duration: __ENV.DURATION || '30s',
  thresholds: {
    checks: ['rate>0.99'],
    http_req_failed: ['rate<0.01'],
  },
};

export function setup() {
  const res = http.post(`${BASE}/v1/merchants`, JSON.stringify({ name: 'Load test', email: 'load@example.com' }));
  if (res.status !== 201) throw new Error(`registration failed: ${res.status}`);
  return { key: res.json('api_key'), run: Date.now() };
}

export default function ({ key, run }) {
  const id = `${run}-${exec.vu.idInTest}-${exec.vu.iterationInInstance}`;
  const params = (suffix) => ({
    headers: { Authorization: `Bearer ${key}`, 'Idempotency-Key': `${id}-${suffix}` },
  });

  const created = http.post(`${BASE}/v1/payments`, JSON.stringify({ amount: 4200, currency: 'USD' }), params('create'));
  if (!check(created, { created: (r) => r.status === 201 })) return;
  const payment = `${BASE}/v1/payments/${created.json('id')}`;

  const confirmed = http.post(`${payment}/confirm`, JSON.stringify({ payment_method: 'tok_success' }), {
    ...params('confirm'),
    tags: { name: 'confirm' },
  });
  check(confirmed, { succeeded: (r) => r.json('status') === 'succeeded' });

  check(http.get(payment, { ...params('read'), tags: { name: 'read' } }), { read: (r) => r.status === 200 });
}
