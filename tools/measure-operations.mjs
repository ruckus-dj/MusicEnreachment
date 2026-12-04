#!/usr/bin/env node
// Read-only diagnostic. Run with --help for limits and examples.
import http from 'node:http';
import { performance } from 'node:perf_hooks';

const paths = {
  pipeline: '/api/operations/pipeline',
  current: '/api/operations/current?status=all',
};
const defaults = { route: 'both', port: 8787, seconds: 90 };
for (const route of Object.keys(paths)) {
  defaults[`${route}-rate`] = 2;
  defaults[`${route}-max-in-flight`] = 2;
  defaults[`${route}-timeout-ms`] = 5000;
}

const help = `Usage: node tools/measure-operations.mjs [options]
  --route pipeline|current|both   (default both)
  --port 1..65535                 (default 8787; host is always 127.0.0.1)
  --seconds 0.01..3600            (default 90)
  --pipeline-rate, --current-rate 0.01..1000 requests/second (default 2)
  --pipeline-max-in-flight, --current-max-in-flight 1..1000 (default 2)
  --pipeline-timeout-ms, --current-timeout-ms 1..60000 (default 5000)
Each option takes a separate value. At most 1,000,000 slots per route.
Example: node tools/measure-operations.mjs --route pipeline --seconds 10 --pipeline-rate 2
Only GET requests to the two fixed paths are made. No redirects are followed.
Per-route bounded keep-alive connections are not directly comparable to the
old one-connection-per-request measurement.
Slots are open-loop; late slots are skipped and full route quotas drop slots.
Latency is scheduled start to full body, for successful responses only. P99
needs at least 100 successful samples; failures make percentiles nonoverall.
`;

function slotCount(seconds, rate) {
  const duration = seconds * 1000;
  const interval = 1000 / rate;
  let count = Math.ceil(seconds * rate);
  while (count > 0 && (count - 1) * interval >= duration) count--;
  while (count * interval < duration) count++;
  return count;
}

function options(args) {
  const result = { ...defaults };
  for (let i = 0; i < args.length; i++) {
    if (args[i] === '--help') {
      console.log(help);
      process.exit(0);
    }
    const key = args[i].startsWith('--') ? args[i].slice(2) : '';
    if (!(key in defaults) || i + 1 >= args.length) throw new Error(`Unknown or incomplete option: ${args[i]}`);
    result[key] = args[++i];
  }
  if (!['pipeline', 'current', 'both'].includes(result.route)) throw new Error('Invalid route');
  for (const [key, value] of Object.entries(result)) {
    if (key === 'route') continue;
    const n = Number(value);
    const integer = key === 'port' || key.endsWith('max-in-flight') || key.endsWith('timeout-ms');
    const [min, max] = key === 'port' ? [1, 65535]
      : key === 'seconds' ? [0.01, 3600]
        : key.endsWith('-rate') ? [0.01, 1000]
          : key.endsWith('max-in-flight') ? [1, 1000] : [1, 60000];
    if (!Number.isFinite(n) || n < min || n > max || (integer && !Number.isInteger(n))) {
      throw new Error(`Invalid ${key}: expected ${integer ? 'integer ' : ''}${min}..${max}`);
    }
    result[key] = n;
  }
  for (const route of Object.keys(paths)) {
    if (slotCount(result.seconds, result[`${route}-rate`]) > 1_000_000) throw new Error(`Too many ${route} slots`);
  }
  return result;
}

function measure(route, config, start) {
  const rate = config[`${route}-rate`];
  const total = slotCount(config.seconds, rate);
  const interval = 1000 / rate;
  const counts = { skipped: 0, dropped: 0, client_timeout: 0, network: 0, non_2xx: 0, success: 0 };
  const non2xxStatuses = {};
  const agent = new http.Agent({ keepAlive: true, maxSockets: config[`${route}-max-in-flight`] });
  const samples = [];
  let slot = 0;
  let inFlight = 0;
  let launched = 0;
  let doneScheduling = false;

  return new Promise((resolve) => {
    function finish() {
      if (!doneScheduling || inFlight) return;
      agent.destroy();
      samples.sort((a, b) => a - b);
      const percentile = (p) => samples.length ? samples[Math.ceil(p * samples.length) - 1] : null;
      resolve({
        path: paths[route], rate_per_second: rate, seconds: config.seconds,
        max_in_flight: config[`${route}-max-in-flight`], timeout_ms: config[`${route}-timeout-ms`],
        offered: total, launched, counts, non_2xx_statuses: non2xxStatuses,
        all_offered_succeeded: counts.success === total,
        successful_latency_ms: {
          basis: 'scheduled start to complete response body; successes only, not overall',
          sample_count: samples.length, p50: percentile(0.5), p95: percentile(0.95),
          p99: percentile(0.99), p99_interpretable: samples.length >= 100,
          p99_min_samples: 100,
        },
      });
    }

    function launch(scheduled) {
      launched++;
      inFlight++;
      let settled = false;
      let timedOut = false;
      const req = http.get({ hostname: '127.0.0.1', port: config.port, path: paths[route], agent }, (res) => {
        res.resume();
        res.on('end', () => {
          if (res.statusCode >= 200 && res.statusCode < 300) settle('success');
          else settle('non_2xx', res.statusCode);
        });
        res.on('error', () => settle(timedOut ? 'client_timeout' : 'network'));
        res.on('aborted', () => settle(timedOut ? 'client_timeout' : 'network'));
      });
      const timer = setTimeout(() => {
        timedOut = true;
        req.destroy();
        settle('client_timeout');
      }, config[`${route}-timeout-ms`]);
      req.on('error', () => settle(timedOut ? 'client_timeout' : 'network'));
      function settle(outcome, status) {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        counts[outcome]++;
        if (outcome === 'non_2xx') non2xxStatuses[status] = (non2xxStatuses[status] ?? 0) + 1;
        if (outcome === 'success') samples.push(performance.now() - scheduled);
        inFlight--;
        finish();
      }
    }

    function tick() {
      const now = performance.now();
      // Discard all but the latest due slot, never catch up in a burst.
      const latestDue = Math.min(total - 1, Math.floor((now - start) / interval));
      if (latestDue < slot) {
        setTimeout(tick, Math.max(1, start + slot * interval - now));
        return;
      }
      counts.skipped += latestDue - slot;
      slot = latestDue;
      // A delayed callback after the measurement window must not launch.
      if (now >= start + config.seconds * 1000) {
        counts.skipped += total - slot;
        slot = total;
      } else {
        if (inFlight >= config[`${route}-max-in-flight`]) counts.dropped++;
        else launch(start + slot * interval);
        slot++;
      }
      if (slot >= total) {
        doneScheduling = true;
        finish();
      } else {
        setTimeout(tick, Math.max(1, start + slot * interval - performance.now()));
      }
    }
    tick();
  });
}

try {
  const config = options(process.argv.slice(2));
  const routes = config.route === 'both' ? Object.keys(paths) : [config.route];
  const start = performance.now();
  const results = await Promise.all(routes.map((route) => measure(route, config, start)));
  console.log(JSON.stringify({ host: '127.0.0.1', port: config.port, routes: Object.fromEntries(routes.map((r, i) => [r, results[i]])) }, null, 2));
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
