#!/usr/bin/env python3
"""Reference contract checks, not GoDDI or OrbStack runtime tests."""
import csv, json, copy, tempfile, hashlib
from datetime import datetime, timezone, timedelta
from zoneinfo import ZoneInfo
from pathlib import Path
from jsonschema import Draft202012Validator
import yaml
from check_evidence import validate_commercial, digest, need
R=Path(__file__).resolve().parents[1]
a=yaml.safe_load((R/'contracts/openapi.yaml').read_text());s=a['components']['schemas'];p=json.loads((R/'qa/local-plan.json').read_text());
def ok(schema,instance,valid=True):
 need(Draft202012Validator(s[schema]).is_valid(instance)==valid,'schema unexpected '+schema+str(instance))
ok('PresentationSettings',{'locale':'zh-CN','timeZone':'Asia/Shanghai'});ok('PresentationSettings',{'locale':'fr-FR','timeZone':'UTC'},False);ok('PresentationSettingsPatch',{},False);ok('PresentationSettingsPatch',{'timeZone':'UTC','extra':True},False);ok('PresentationSettingsPatch',{'locale':'en-US'});ok('PresentationSettingsPatch',{'locale':None},False);need(s['PresentationSettings']['properties']['locale']['default']=='zh-CN' and s['PresentationSettings']['properties']['timeZone']['default']=='Asia/Shanghai','default drift')
# JSON schema shape alone does not enforce tzdb membership; reference service rule.
allowed={'UTC','Asia/Shanghai','America/Los_Angeles','Asia/Kathmandu'}
for name in ['UTC','Asia/Shanghai','America/Los_Angeles','Asia/Kathmandu']:need(name in allowed and ZoneInfo(name),'valid timezone')
for name in ['Local','CST','+08:00','../UTC','Etc/NotFound']:need(name not in allowed,'invalid timezone reference accepted')
z=ZoneInfo('America/Los_Angeles');utc=timezone.utc
def candidates(naive):
 result=set()
 for fold in (0,1):
  t=naive.replace(tzinfo=z,fold=fold).astimezone(utc)
  if t.astimezone(z).replace(tzinfo=None)==naive:result.add(t)
 return sorted(result)
need(len(candidates(datetime(2026,3,8,2,30)))==0,'DST gap');v=candidates(datetime(2026,11,1,1,30));need(len(v)==2 and (v[1]-v[0]).total_seconds()==3600,'DST fold')
for date,hours in [(datetime(2026,3,8),23),(datetime(2026,11,1),25)]:
 start=date.replace(tzinfo=z).astimezone(utc);end=(date+timedelta(days=1)).replace(tzinfo=z).astimezone(utc);need((end-start).total_seconds()==hours*3600,'calendar day duration')
now=datetime(2026,12,7,12,0,tzinfo=utc);need(all(now.astimezone(ZoneInfo(x)).astimezone(utc)==now for x in allowed),'display shifted UTC instant')
# DDI schema shape and boundary negatives; semantic protocol rules remain real product tests.
ok('DhcpScopesPatch',{'leaseSeconds':299},False);ok('DhcpScopesPatch',{'leaseSeconds':86401},False);ok('DhcpScopesPatch',{'leaseSeconds':3600});ok('DhcpPoolsPatch',{'kind':'prefix_delegation','delegatedPrefixLength':129},False);ok('DhcpPoolsPatch',{'kind':'prefix_delegation','delegatedPrefixLength':56});ok('IpamVlansPatch',{'number':0},False);ok('IpamVlansPatch',{'number':4095},False);ok('IpamVlansPatch',{'number':4094});ok('DnsRecordsPatch',{'rrtype':'HTTPS'});ok('DnsRecordsPatch',{'rrtype':'OTHER','rrtypeCode':65535},False);ok('DnsRecordsPatch',{'rrtype':'ANY'},False);ok('DhcpOptionsPatch',{'family':5},False);ok('DhcpOptionsPatch',{'code':65536},False)
# All internal references resolve and path vars explicitly declared per operation.
def walk(x):
 if isinstance(x,dict):
  if '$ref' in x:
   ref=x['$ref'];need(ref.startswith('#/'),'external/unresolved reference '+ref);q=a
   for part in ref[2:].split('/'):q=q[part.replace('~1','/').replace('~0','~')]
  for y in x.values():walk(y)
 elif isinstance(x,list):
  for y in x:walk(y)
walk(a)
import re
for path,ms in a['paths'].items():
 for op in ms.values():need(set(re.findall(r'\{([^}]+)\}',path))=={q['name'] for q in op.get('parameters',[]) if q['in']=='path' and q.get('required') is True},'path parameter drift '+path)
for method in ('get','patch'):
 op=a['paths']['/system/presentation'][method];need(any(q['name']=='X-Draft-Id' for q in op['parameters']),'settings bypass draft')
need({q['name'] for q in a['paths']['/system/presentation']['patch']['parameters']} >= {'X-Draft-Id','X-Draft-If-Match','X-CSRF-Token'},'settings CAS/CSRF missing')
with (R/'qa/r11-acceptance.csv').open(encoding='utf-8-sig',newline='') as f:cases=list(csv.DictReader(f))
subs={x['id']:x for x in p['subcases']};need(len(cases)==38 and all(subs[x['testId']+'::main']['assertion']==x['expected'] and subs[x['testId']+'::main']['environment']==x['environment'] for x in cases),'special case trace')
with (R/'qa/commercial-delivery.csv').open(encoding='utf-8-sig',newline='') as f:rows=list(csv.DictReader(f))
need(len(rows)==11 and p['commercialDeliveryRequired'] and all(x['localStatus']=='NOT_RUN' and x['productionStatus']=='DEFERRED_EXTERNAL' for x in rows),'commercial matrix status')
with tempfile.TemporaryDirectory() as d:
 root=Path(d);path=root/'synthetic.txt';path.write_text('synthetic contract test only');ref={'path':'synthetic.txt','sha256':digest(path)};seen={x['id']:hashlib.sha256(x['id'].encode()).hexdigest() for x in p['subcases']};report={'status':'PASS_LOCAL','items':{r['id']:{'localStatus':'PASS_LOCAL','productionStatus':'DEFERRED_EXTERNAL','resultDigests':{x['id']:seen[x['id']] for x in p['subcases'] if x['parent'] in r['testIds'].split(';')},'attachments':[ref]} for r in rows}}
 validate_commercial(root,report,seen,p,rows);n=0
 for mutation in ('missing','ga','wrongdigest','noattachment','fail'):
  b=copy.deepcopy(report)
  if mutation=='missing':b['items'].pop('CD01')
  elif mutation=='ga':b['items']['CD01']['productionStatus']='GA'
  elif mutation=='wrongdigest':b['items']['CD01']['resultDigests']={}
  elif mutation=='noattachment':b['items']['CD01']['attachments']=[]
  else:b['status']='FAIL'
  try:validate_commercial(root,b,seen,p,rows)
  except (ValueError,KeyError):n+=1;continue
  raise AssertionError('commercial negative accepted '+mutation)
 print(f'DESIGN_PASS: {n} commercial evidence rejection controls; 11 deliverables bound to actual plan IDs (synthetic only).')
print('DESIGN_PASS: settings schema defaults, locale negatives, reference timezone DST 23/25h and ambiguous/nonexistent local time, DDI boundary schemas, internal refs and required path params; 38 specialist cases mapped. Host tzdb reference only; not pinned runtime validation.')

# V3.8 conditional full-resource validation and patch merge negative controls.
def merge(current,patch):
 result=copy.deepcopy(current)
 for k,v in patch.items():
  if v is None:result.pop(k,None)
  else:result[k]=v
 return result
zone='00000000-0000-4000-8000-000000000001'
rr={'zoneId':zone,'name':'a.example.','rrtype':'OTHER','ttl':60,'rdata':'\\# 1 00','rrtypeCode':65400}
ok('DnsRecordsWrite',rr);ok('DnsRecordsWrite',{k:v for k,v in rr.items() if k!='rrtypeCode'},False)
for code in (1,28,41,249,250,251,252,255,256,257):ok('DnsRecordsWrite',dict(rr,rrtypeCode=code),False)
ok('DnsRecordsPatch',{'rrtype':'A','rrtypeCode':None,'rdata':'192.0.2.1'});ok('DnsRecordsPatch',{'name':None},False)
ok('DnsRecordsWrite',merge(rr,{'rrtype':'A','rdata':'192.0.2.1'}),False);ok('DnsRecordsWrite',merge(rr,{'rrtype':'A','rrtypeCode':None,'rdata':'192.0.2.1'}))
pool={'scopeId':zone,'start':'2001:db8::','end':'2001:db8:0:ff00::','enabled':True,'kind':'prefix_delegation','delegatedPrefixLength':64}
ok('DhcpPoolsWrite',pool);ok('DhcpPoolsWrite',{k:v for k,v in pool.items() if k!='delegatedPrefixLength'},False);ok('DhcpPoolsWrite',dict(pool,kind='address'),False);ok('DhcpPoolsPatch',{'kind':'address','delegatedPrefixLength':None});ok('DhcpPoolsWrite',merge(pool,{'kind':'address','delegatedPrefixLength':None}));ok('DhcpPoolsWrite',merge(pool,{'kind':None,'delegatedPrefixLength':None}));ok('DhcpPoolsPatch',{'enabled':None},False)
print('DESIGN_PASS: full RR/PD conditional validation, explicit optional null, merged-resource negatives and default address pool; shape only, no protocol execution.')
