#!/usr/bin/env python3
"""Read-only design/contract checks; never a product acceptance runner."""
import csv,hashlib,importlib.util,itertools,json,sqlite3,subprocess,sys,tempfile,zipfile
from pathlib import Path
import yaml
from jsonschema import Draft202012Validator
from check_evidence import obj,manifest,need,digest
R=Path(__file__).resolve().parents[1]
def rows(p):
 with p.open(encoding='utf-8-sig',newline='') as f:return list(csv.DictReader(f))
def check_dag(g):
 ids={x['id'] for x in g};done=set()
 while done!=ids:
  nxt={x['id'] for x in g if set(x['requires'])<=done};need(nxt-done,'gate dependency cycle or unknown prerequisite');done|=nxt
# Verify archive exact predecessor and compare immutable contract inputs. Run old checks inside temp, never rewrite active files.
manifest(R)
with tempfile.TemporaryDirectory() as td:
 t=Path(td); z=zipfile.ZipFile(R/'archive/V3.7-DDI.zip');need(z.testzip() is None,'archive CRC');z.extractall(t);b=t/'goddi-v3.7';manifest(b)
 for f in ('contracts/core-ddl.sql','contracts/hold-reference.sql','contracts/ha-envelope.schema.json','contracts/ha-transaction.schema.json','contracts/ha-golden-vectors.json','qa/acceptance.csv','qa/mac-acceptance.csv','qa/orb-acceptance.csv','qa/r9-acceptance.csv','qa/r10-acceptance.csv','qa/r11-acceptance.csv','qa/test-applicability.csv','contracts/features.csv','contracts/pages.csv','qa/commercial-delivery.csv'):
  need(digest(R/f)==digest(b/f),'unchanged contract drift '+f)
 p=obj(R/'qa/local-plan.json');old=obj(b/'qa/local-plan.json');need(len(old['parents'])==555 and len(old['subcases'])==818,'prior counts');need(p['parents'][:555]==old['parents'] and p['subcases'][:818]==old['subcases'],'old acceptance changed')
 for k in ('localMethodOverrides','requiredWorkloadProfile','labOnlySubcases','legacyExtensionPolicy'):need(p[k]==old[k],'prior plan semantics drift '+k)
 need({k:v for k,v in p['localAssertionOverrides'].items() if k!='R11-038::main'}==old['localAssertionOverrides'],'unexpected local assertion override')
 need('R11-038::main' in p['localAssertionOverrides'],'missing terminal cycle fix')
 for f in ('contracts/api-inventory.csv','qa/api-conformance.csv'):
  prior=rows(b/f);need(rows(R/f)[:len(prior)]==prior,'old operation trace changed '+f)
 oldapi=yaml.safe_load((b/'contracts/openapi.yaml').read_text());newapi=yaml.safe_load((R/'contracts/openapi.yaml').read_text());need(all(newapi['paths'][k]==v for k,v in oldapi['paths'].items()),'previous operation shape changed')
 if '--history-regression' in sys.argv:
  a=subprocess.run([sys.executable,str(b/'tools/check_design.py')],cwd=b,capture_output=True,text=True);need(a.returncode==0,'legacy design regression '+a.stdout+' '+a.stderr);print(a.stdout.strip())
 else:print('HISTORY_RUNTIME_NOT_RUN: use --history-regression for recursive archived reference checks; prior manifest and immutable contracts checked.')
 print('DESIGN_PASS: V3.7 sealed archive manifest and immutable contract check; 555 parent rows and 818 subcases exact; 169 previous operations and conformance rows retained.')
# Cross-references and unique authoritative owner.
f=rows(R/'contracts/features.csv');a=rows(R/'contracts/api-inventory.csv');pages=rows(R/'contracts/pages.csv');need((len(f),len(a),len(pages))==(78,169,51),'count drift');ids={x['id'] for x in f};need(all(x['featureId'] in ids for x in a+pages),'missing feature reference');api=yaml.safe_load((R/'contracts/openapi.yaml').read_text());ops={(m.upper(),'/api/v2'+k):v['operationId'] for k,ms in api['paths'].items() for m,v in ms.items()};need(len(ops)==169 and all(ops[(x['method'],x['path'])]==x['operationId'] for x in a),'API inventory drift');need(all(x['primaryApi'] in {k for _,k in ops} for x in pages),'page route drift')
for sch in api['components']['schemas'].values():Draft202012Validator.check_schema(sch)
for name in ['contracts/ha-envelope.schema.json','contracts/ha-transaction.schema.json','qa/evidence.schema.json']:Draft202012Validator.check_schema(obj(R/name))
idx=obj(R/'contracts/authority-index.json');spec=(R/'SPEC.md').read_text();need(len(idx['rules'])==10 and all(spec.count('（'+x['id']+'）')==1 and all((R/y).is_file() for y in x['associated']) for x in idx['rules']),'normative index invalid');need(not (R/'docs').exists() and len(list(R.rglob('AGENTS.md')))==1,'parallel AI instructions')
check_dag(obj(R/'qa/mac-gates.json')['gates']);check_dag(obj(R/'qa/gate-contract.json')['gates']);g=obj(R/'qa/mac-gates.json');need(g['profiles']==['MAC_LAB'] and g['policy']['orbStackRequired'] and not g['policy']['productionDeferredBlocksLocal'],'environment drift')
parents={x['id']:x for x in p['parents']};subs={x['id']:x for x in p['subcases']};need(len(parents)==len(p['parents'])==571 and len(subs)==len(p['subcases'])==834,'plan counts/unique');need({x['parent'] for x in subs.values()}==set(parents) and all(x['gate']==parents[x['parent']]['gate'] for x in subs.values()),'parent mapping');need(sum(x.endswith('-browser') for x in subs)==51,'page cases');need(set(p['localAssertionOverrides'])<=set(subs) and set(p['localMethodOverrides'])<=set(parents) and set(p['labOnlySubcases'])<=set(subs),'override references');need(all(x['status']=='NOT_RUN' for x in p['parents']),'fake test completion');need(len(p['requiredWorkloadProfile'])==6,'soak mapping')
print('DESIGN_PASS: 78 features, 169 operations, 51 pages; 571 parents, 834 subcases; 10 rule owners; M/G DAG, explicit local override IDs and soak profiles.')
# Unified safety policy independent truth table.
s=obj(R/'contracts/state-contract.json')['permissionPolicy'];count=0
for prof,role,health,flags in itertools.product(['S1','H2'],['solo','owner','mirror','fenced'],['disabled','healthy','degraded','recovering','stale','quarantine','write_blocked'],itertools.product([False,True],repeat=7)):
 got=health in s['roles'].get(prof,{}).get(role,[]) and all(flags[:6]) and (health!='recovering' or flags[6]);expected=all(flags[:6]) and ((prof=='S1' and role=='solo' and health=='disabled') or (prof=='H2' and role=='owner' and (health in ('healthy','degraded') or health=='recovering' and flags[6])));need(got==expected,'permission policy drift');count+=1
need('lease/prefix promising' in obj(R/'contracts/state-contract.json')['rules']['canSendAck'] and 'never changes a lease commitment' in obj(R/'contracts/state-contract.json')['rules']['canSendNonPromisingReply'],'reply/commit policy missing')
print('DESIGN_PASS: unified safety policy '+str(count)+' combinations (reference only).')
# Real SQLite new reference negative controls and rollback.
with tempfile.TemporaryDirectory() as td:
 file=Path(td)/'hold.db';c=sqlite3.connect(file);c.executescript((R/'contracts/hold-reference.sql').read_text());c.execute('PRAGMA journal_mode=WAL');c.execute('PRAGMA synchronous=FULL');need(c.execute('PRAGMA recursive_triggers').fetchone()[0]==1,'recursive triggers off')
 def ins(i,lo,hi,space='s',family=4,expiry=100,replace=False):
  c.execute(('INSERT OR REPLACE' if replace else 'INSERT')+' INTO resource_hold VALUES (?,?,?,?,?,?,?,?)',(i,space,family,lo.to_bytes(4 if family==4 else 16,'big'),hi.to_bytes(4 if family==4 else 16,'big'),i,expiry,1))
 def bad(fn):
  try:fn()
  except sqlite3.IntegrityError:return
  raise AssertionError('expected SQLite rejection')
 ins('a',1,1);c.commit();bad(lambda:ins('a',2,2,replace=True));bad(lambda:ins('b',1,1));ins('b',1,1,'other');ins('v6',100,200,family=6,expiry=None);bad(lambda:ins('ov',150,250,family=6));bad(lambda:c.execute("UPDATE resource_hold SET revision=2,safe_reuse_ms=99 WHERE hold_id='a'"));bad(lambda:c.execute("DELETE FROM resource_hold WHERE hold_id='a'"));bad(lambda:c.execute("INSERT INTO hold_release_audit VALUES ('v6',1,'trusted_expiry',zeroblob(32),10000)"));c.commit()
 c.execute("INSERT INTO hold_release_audit VALUES ('a',1,'trusted_expiry',zeroblob(32),100)");need(c.execute("SELECT count(*) FROM resource_hold WHERE hold_id='a'").fetchone()[0]==0,'release not atomic');c.rollback();need(c.execute("SELECT count(*) FROM resource_hold WHERE hold_id='a'").fetchone()[0]==1 and c.execute('SELECT count(*) FROM hold_release_audit').fetchone()[0]==0,'rollback lost hold');
 c.execute("INSERT INTO hold_release_audit VALUES ('a',1,'trusted_expiry',zeroblob(32),100)");c.commit();bad(lambda:c.execute("INSERT OR REPLACE INTO hold_release_audit VALUES ('a',1,'trusted_expiry',randomblob(32),200)"));bad(lambda:c.execute("DELETE FROM hold_release_audit WHERE hold_id='a'"));bad(lambda:ins('a',2,2));ins('new',1,1);c.commit();c.close();c=sqlite3.connect(file);need(c.execute("SELECT count(*) FROM resource_hold WHERE hold_id='new'").fetchone()[0]==1,'reopen lost hold');c.execute('PRAGMA recursive_triggers=OFF');bad(lambda:ins('new',2,2,replace=True));bad(lambda:c.execute("INSERT OR REPLACE INTO hold_release_audit VALUES ('a',1,'trusted_expiry',randomblob(32),200)"));c.close()
 print('DESIGN_PASS: file SQLite WAL/FULL; duplicate-ID REPLACE, audit REPLACE even with recursive_triggers OFF, overlap/expiry/infinity/release atomicity/rollback/reopen controls.')
subprocess.run([sys.executable,str(R/'tools/test_evidence.py')],check=True)
subprocess.run([sys.executable,str(R/'tools/check_ddi.py')],check=True)
newrows=rows(R/'qa/r12-acceptance.csv');need(len(newrows)==16 and all(subs[x['testId']+'::main']['assertion']==x['expected'] and subs[x['testId']+'::main']['environment']==x['environment'] for x in newrows),'R12 case trace')
print('DESIGN_PASS: 16 new specialist cases mapped; R11-038 local pre-review override explicit.')
if importlib.util.find_spec('openapi_spec_validator'):
 from openapi_spec_validator import validate
 validate(api);print('DESIGN_PASS: dedicated OpenAPI validator')
else:
 print('BLOCKED_DESIGN_STRICT: openapi-spec-validator missing; structural/meta-schema checks only.')
 if '--strict' in sys.argv:sys.exit(2)
print('PRODUCT_NOT_RUN: real GoDDI, macOS/OrbStack, full repository/legacy audit, actual migration, wire/cryptography, performance, soak, hardware and legal.')
