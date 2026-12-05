// Static guard: the gate ledger and acceptance docs must cite the same
// canonical H2 aggregate report as the newest report on disk.
const fs = require('fs');
const path = require('path');
const root = path.join(__dirname, '..', '..');
function findSessionRoot() {
  const ledgerRel = path.join('architecture', 'G5-生产候选门禁清单.md');
  const candidates = [];
  if (process.env.GODDI_SESSION_ROOT) candidates.push(process.env.GODDI_SESSION_ROOT);
  let dir = root;
  for (let i = 0; i < 8; i += 1) {
    candidates.push(dir);
    candidates.push(path.join(dir, 'goddi'));
    dir = path.dirname(dir);
  }
  const found = candidates.find(candidate => fs.existsSync(path.join(candidate, ledgerRel)));
  return found || null;
}
const sessionRoot = findSessionRoot();
let failures = 0;
const fail = msg => { console.log('FAIL | ' + msg); failures++; };
const read = rel => fs.readFileSync(path.join(root, rel), 'utf8');

const reportDir = path.join(root, 'tests/h2/reports');
const reports = fs.existsSync(reportDir)
  ? fs.readdirSync(reportDir)
      .filter(f => /^H2-REPORT-\d{8}T\d{6}Z\.json$/.test(f))
      .sort()
  : [];
if (!reports.length) {
  // No report on disk means there is nothing for this guard to compare, which
  // is exactly why CI skips it (see README: 23 of 24 suites). Report the skip
  // explicitly instead of crashing on an undefined index.
  console.log('SKIP h2-report-ref: no tests/h2/reports/H2-REPORT-<ts>.json found (generate one with "make h2-report" to run this guard)');
  process.exit(0);
}
const canonical = reports[reports.length - 1].replace(/\.json$/, '');

const g5 = sessionRoot
  ? fs.readFileSync(path.join(sessionRoot, 'architecture/G5-生产候选门禁清单.md'), 'utf8')
  : null;
const readOrNull = rel => {
  const abs = path.join(root, rel);
  if (!fs.existsSync(abs)) {
    fail(rel + ' is missing, so its citation cannot be checked');
    return null;
  }
  return fs.readFileSync(abs, 'utf8');
};
const conclusion = readOrNull('docs/acceptance/H2_ACCEPTANCE_CONCLUSION.md');
const docker = readOrNull('docs/acceptance/H2_DOCKER_ACCEPTANCE.md');
const references = [
  ['H2_ACCEPTANCE_CONCLUSION.md', conclusion],
  ['H2_DOCKER_ACCEPTANCE.md', docker]
];
if (g5) references.unshift(['G5', g5]);
for (const [name, text] of references) {
  if (text && !text.includes(canonical)) fail(name + ' does not cite canonical ' + canonical);
}
if (failures) {
  console.log('errors: ' + failures);
  process.exit(1);
}
console.log('PASS h2-report-ref canonical=' + canonical + ' g5=' + (g5 ? 'checked' : 'absent'));