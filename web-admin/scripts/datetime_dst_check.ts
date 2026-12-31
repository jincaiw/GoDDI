import assert from 'node:assert/strict';
import { formatAPITime, formatAPITimeWithUTC } from '../src/utils/datetime';

const cases = [
  { name: 'before_us_spring_forward', value: '2026-03-08T09:30:00Z', wantOffset: 'GMT-8' },
  { name: 'after_us_spring_forward', value: '2026-03-08T10:30:00Z', wantOffset: 'GMT-7' },
  { name: 'before_us_fall_back', value: '2026-11-01T08:30:00Z', wantOffset: 'GMT-7' },
  { name: 'after_us_fall_back', value: '2026-11-01T09:30:00Z', wantOffset: 'GMT-8' }
];

const output = cases.map(({ name, value, wantOffset }) => {
  const rendered = formatAPITime(value);
  return { name, value, rendered, wantOffset, ok: rendered.includes(wantOffset) };
});

for (const { value, wantOffset } of cases) {
  const paired = formatAPITimeWithUTC(value);
  assert.ok(paired.includes(wantOffset) && paired.includes(' · '));
  assert.equal(formatAPITimeWithUTC(value, '-', true), paired);
}
for (const invalid of ['', 'bad', '0001-01-01T00:00:00Z', '0000-00-00 00:00:00']) {
  assert.equal(formatAPITimeWithUTC(invalid), '-');
}
const saved = process.env.TZ;
try {
  process.env.TZ = 'UTC';
  const value = cases[0].value;
  const utc = formatAPITime(value);
  assert.match(utc, /GMT|UTC/);
  assert.equal(formatAPITimeWithUTC(value), `${utc} · ${utc}`);
  assert.equal(formatAPITimeWithUTC(value, '-', true), utc);
} finally {
  if (saved) process.env.TZ = saved;
  else delete process.env.TZ;
}
process.stdout.write(`${JSON.stringify({ timezone: process.env.TZ || '', cases: output }, null, 2)}\n`);
if (output.some((entry) => !entry.ok)) process.exit(1);
