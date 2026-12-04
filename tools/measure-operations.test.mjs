import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import http from 'node:http';
import { once } from 'node:events';
import test from 'node:test';

const script = new URL('./measure-operations.mjs', import.meta.url).pathname;

function run(args) {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [script, ...args]);
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (data) => { stdout += data; });
    child.stderr.on('data', (data) => { stderr += data; });
    child.on('error', reject);
    child.on('close', (code) => resolve({ code, stdout, stderr }));
  });
}

test('fixed GET routes have independent quotas and time out while reading a body', async (t) => {
  const seen = [];
  let pipelineRequests = 0;
  const server = http.createServer((req, res) => {
    seen.push([req.method, req.url]);
    if (req.url.startsWith('/api/operations/current')) {
      res.writeHead(200);
      res.write('partial');
      setTimeout(() => res.end('done'), 250);
    } else {
      res.writeHead(pipelineRequests++ % 2 === 0 ? 500 : 503);
      res.end('failure');
    }
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => server.close());
  const result = await run([
    '--port', String(server.address().port), '--seconds', '0.2',
    '--pipeline-rate', '20', '--current-rate', '20',
    '--current-max-in-flight', '1', '--current-timeout-ms', '150',
  ]);
  assert.equal(result.code, 0, result.stderr);
  const { pipeline, current } = JSON.parse(result.stdout).routes;
  for (const route of [pipeline, current]) {
    assert.equal(route.offered, 4);
    assert.equal(route.offered, route.counts.skipped + route.counts.dropped + route.launched);
    assert.equal(route.launched, route.counts.success + route.counts.non_2xx + route.counts.network + route.counts.client_timeout);
  }
  assert.ok(pipeline.counts.non_2xx > 0);
  assert.ok(pipeline.non_2xx_statuses['500'] > 0);
  assert.ok(pipeline.non_2xx_statuses['503'] > 0);
  assert.equal(Object.values(pipeline.non_2xx_statuses).reduce((a, b) => a + b, 0), pipeline.counts.non_2xx);
  assert.equal(pipeline.all_offered_succeeded, false);
  assert.ok(current.counts.dropped > 0);
  assert.ok(current.counts.client_timeout > 0);
  assert.equal(current.successful_latency_ms.p99, null);
  assert.equal(current.successful_latency_ms.p99_interpretable, false);
  assert.ok(seen.every(([method, path]) => method === 'GET' && ['/api/operations/pipeline', '/api/operations/current?status=all'].includes(path)));
});

test('successful body latency and invalid option bounds', async (t) => {
  const server = http.createServer((_req, res) => { res.end('ok'); });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => server.close());
  const result = await run(['--port', String(server.address().port), '--route', 'pipeline', '--seconds', '0.1', '--pipeline-rate', '10']);
  assert.equal(result.code, 0, result.stderr);
  const route = JSON.parse(result.stdout).routes.pipeline;
  assert.equal(route.counts.success, 1);
  assert.equal(route.all_offered_succeeded, true);
  assert.deepEqual(route.non_2xx_statuses, {});
  assert.ok(route.successful_latency_ms.p99 >= 0);
  assert.equal(route.successful_latency_ms.p99_interpretable, false);
  const invalid = await run(['--pipeline-rate', '1001']);
  assert.notEqual(invalid.code, 0);
  assert.match(invalid.stderr, /Invalid pipeline-rate/);
});

test('fractional duration excludes a slot at the window end', async (t) => {
  const server = http.createServer((_req, res) => res.end('ok'));
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => server.close());
  const result = await run([
    '--port', String(server.address().port), '--route', 'pipeline',
    '--seconds', '0.14', '--pipeline-rate', '100',
  ]);
  assert.equal(result.code, 0, result.stderr);
  const route = JSON.parse(result.stdout).routes.pipeline;
  assert.equal(route.offered, 14);
  assert.equal(route.offered, route.counts.skipped + route.counts.dropped + route.launched);
});
