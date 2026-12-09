import { formatAPITime } from '../src/utils/datetime';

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

process.stdout.write(`${JSON.stringify({ timezone: process.env.TZ || '', cases: output }, null, 2)}\n`);
if (output.some((entry) => !entry.ok)) process.exit(1);
