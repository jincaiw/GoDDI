#!/usr/bin/env python3
"""Structural coverage and integrity only. Does not prove behavior, provenance or GA."""
import argparse, csv, hashlib, json, math, re, stat, struct, sys
from pathlib import Path
from jsonschema import Draft202012Validator
R=Path(__file__).resolve().parents[1]
HEX=re.compile(r'[a-f0-9]{64}\Z'); ARCH={'amd64':62,'arm64':183}
def need(ok,msg):
    if not ok: raise ValueError(msg)
def digest(p):
    h=hashlib.sha256()
    with p.open('rb') as f:
        for b in iter(lambda:f.read(1024*1024),b''):h.update(b)
    return h.hexdigest()
def canonical(obj):return json.dumps(obj,sort_keys=True,separators=(',',':'),ensure_ascii=False,allow_nan=False).encode('utf-8')
def h(obj):return hashlib.sha256(canonical(obj)).hexdigest()
def obj(p):
    def pairs(xs):
        d={}
        for k,v in xs:
            need(k not in d,'duplicate JSON key: '+k);d[k]=v
        return d
    def bad(v):raise ValueError('nonfinite JSON '+v)
    return json.loads(p.read_text(encoding='utf-8'),object_pairs_hook=pairs,parse_constant=bad)
def relpath(rel):
    need(type(rel) is str and rel and "\\" not in rel and not any(ord(c)<32 or ord(c)==127 for c in rel) and all(x not in ("",".","..") for x in rel.split("/")) and not Path(rel).is_absolute(),"invalid relative path")
    return rel
def safe(root,rel):
    relpath(rel)
    p=Path(rel);q=root
    for part in p.parts:
        q=q/part;need(not q.is_symlink(),'symlink rejected')
    need(q.is_file() and q.resolve().is_relative_to(root.resolve()),'missing/outside artifact '+rel)
    need(stat.S_ISREG(q.stat().st_mode) and q.stat().st_nlink==1,'nonregular/hardlinked artifact')
    return q
def artifact(root,a):
    need(set(a)=={'path','sha256'} and type(a['sha256']) is str and HEX.fullmatch(a['sha256']),'invalid artifact reference')
    p=safe(root,a['path']);need(digest(p)==a['sha256'],'artifact hash mismatch '+a['path']);return p
def manifest(root):
    seen=set()
    for line in (root/'MANIFEST.sha256').read_text().splitlines():
        sha,sep,path=line.partition('  ');need(sep and HEX.fullmatch(sha),'bad design manifest line');path=path.removeprefix('./');need(path not in seen and path!='MANIFEST.sha256','duplicate/self manifest');seen.add(path);artifact(root,{'path':path,'sha256':sha})
    files={p.relative_to(root).as_posix() for p in root.rglob('*') if p.is_file() and '__pycache__' not in p.parts and p.name!='MANIFEST.sha256'}
    need(files==seen,'manifest coverage mismatch');return digest(root/'MANIFEST.sha256')
def elf_arch(p):
    with p.open('rb') as f: b=f.read(64)
    need(len(b)==64 and b[:4]==b'\x7fELF' and b[4:7]==b'\x02\x01\x01','not 64bit little-endian ELF')
    need(struct.unpack_from('<H',b,16)[0] in (2,3),'not executable ELF')
    return struct.unpack_from('<H',b,18)[0]
def legacy_plan(root,ref):
    inv=obj(artifact(root,ref));need(type(inv) is list and inv,'missing history inventory');out=[];seen=set()
    for row in inv:
        need(set(row)=={'source','originalId','sourceArtifact','gate','environment','targetArch','assertion','metrics'},'legacy record fields')
        need(all(type(row[k]) is str and row[k].strip() for k in ('source','originalId','assertion')),'empty legacy identity/assertion')
        key=(row['source'],row['originalId']);need(key not in seen,'duplicate historical identity');seen.add(key)
        artifact(root,row['sourceArtifact']);need(row['gate'] in {f'M{i}' for i in range(10)} and row['environment'] in ('native','container','guest') and row['targetArch'] in ('any','amd64','arm64'),'bad legacy execution mapping')
        need(type(row['metrics']) is dict and all(type(v) in (float,int) and math.isfinite(v) and v>=0 and k.startswith(('min','max')) for k,v in row['metrics'].items()),'bad legacy metrics')
        ident='LEGACY::'+h(list(key));out.append({'id':ident,'parent':ident,**{k:row[k] for k in ('gate','environment','targetArch','assertion','metrics')}})
    return out
def validate_commercial(root,report,seen,plan,rows):
    need(report.get('status')=='PASS_LOCAL','commercial local delivery incomplete')
    items=report.get('items');need(type(items) is dict and set(items)=={r['id'] for r in rows},'commercial matrix coverage mismatch')
    for row in rows:
        item=items[row['id']];need(set(item)=={'localStatus','productionStatus','resultDigests','attachments'},'commercial item fields')
        need(item['localStatus']=='PASS_LOCAL' and item['productionStatus']=='DEFERRED_EXTERNAL','commercial status/production claim invalid')
        parents=set(row['testIds'].split(';'));expected={s['id']:seen[s['id']] for s in plan['subcases'] if s['parent'] in parents}
        need({s['parent'] for s in plan['subcases'] if s['parent'] in parents}==parents and item['resultDigests']==expected,'commercial test evidence mismatch '+row['id'])
        need(type(item['attachments']) is list and item['attachments'],'commercial deliverable absent '+row['id'])
        for a in item['attachments']:artifact(root,a)

def validate(root,index,plan=None,design_root=R):
    root=Path(root).resolve();design_root=Path(design_root).resolve();design_hash=manifest(design_root)
    plan=plan if plan is not None else obj(design_root/'qa/local-plan.json');need(index.get('version')=='3.8-READY' and index.get('scope')=='LOCAL_ONLY','wrong version/scope');need(index.get('designSha256')==design_hash,'design mismatch')
    candidate=index['candidateSha256'];m=obj(artifact(root,index['candidateManifest']));need(m['candidateSha256']==candidate==h({k:v for k,v in m.items() if k!='candidateSha256'}),'candidate digest mismatch');need(m['profile']=='MAC_LAB' and m['designSha256']==design_hash,'candidate profile/design mismatch')
    source=obj(artifact(root,m['sourceInventory']));need(type(source) is dict and source and all(type(k) is str and k and type(v) is str and HEX.fullmatch(v) for k,v in source.items()),'bad source inventory');need(m['sourceTreeSha256']==h(source),'source tree inventory digest mismatch')
    import unicodedata
    for k in source:relpath(k)
    need(len({unicodedata.normalize('NFC',k).casefold() for k in source})==len(source),'source inventory macOS path collision')
    # Inventory records source path and content digests. Runner and independent reviewer verify actual repo tree.
    need(m['historyInventory']==index['historyInventory'],'history inventory not bound to candidate')
    binaries={}
    for a in m['binaries']:
        arch=a['arch'];need(arch in ARCH and arch not in binaries,'invalid/duplicate candidate architecture');f=artifact(root,a['artifact']);need(elf_arch(f)==ARCH[arch],'ELF architecture mismatch');binaries[arch]=a['artifact']['sha256']
    need(set(binaries)==set(ARCH),'missing candidate architecture')
    extension=legacy_plan(root,index['historyInventory']);all_cases=plan['subcases']+extension;by={s['id']:s for s in all_cases};need(len(by)==len(all_cases),'duplicate fixed/legacy case ID');expected_profiles=plan.get('requiredWorkloadProfile',{})
    validator=Draft202012Validator(obj(design_root/'qa/evidence.schema.json'));seen={};seen_paths=set();runs={};operators=set()
    for ref in index['results']:
        p=artifact(root,ref);need(p not in seen_paths,'duplicate result path');seen_paths.add(p);x=obj(p);validator.validate(x);ident=x['subcaseId'];need(ident in by and ident not in seen,'unknown/duplicate subcase '+ident);seen[ident]=ref['sha256'];s=by[ident]
        need(x['status']=='PASS_LOCAL' and x['candidateSha256']==candidate and x['designSha256']==design_hash,'not passed/stale candidate '+ident)
        need(x['gate']==s['gate'] and x['environment']==s['environment'],'gate/environment mismatch '+ident);need(s['targetArch']=='any' or s['targetArch']==x['targetArch'],'target arch mismatch '+ident)
        run=obj(artifact(root,x['runManifest']));rid=x['runId'];need(rid not in runs or runs[rid]==x['runManifest']['sha256'],'runId bound to different manifest');runs[rid]=x['runManifest']['sha256']
        for k in ('runId','candidateSha256','environment','targetArch','workloadProfile','executedBinarySha256'):need(run.get(k)==x[k],'run/result mismatch '+k+' '+ident)
        need(run.get('profile')=='MAC_LAB' and type(run.get('operator')) is str and run['operator'].strip(),'missing run operator/profile');operators.add(run['operator']);need(type(run.get('toolVersions')) is dict and run['toolVersions'],'missing tool versions')
        need(x['workloadProfile']==expected_profiles[ident] if ident in expected_profiles else True,'wrong soak profile '+ident)
        if ident.endswith('-build'):
            need(x['executionMode']=='cross_build' and x['executedBinarySha256'] is None and run.get('runtimeOS')=='darwin','build misclassified '+ident)
            need(run.get('builtBinarySha256')==binaries[x['targetArch']],'build artifact mismatch '+ident)
        elif s['environment']=='native':
            need(x['executionMode']=='native_runtime' and run.get('runtimeOS')=='darwin','not macOS native '+ident)
        else:
            need(run.get('runtimeOS')=='linux' and run.get('orbStackVersion') and x['executionMode'] in ('native_runtime','emulated_runtime'),'not actual local Linux runtime '+ident)
            if ident in plan.get('labOnlySubcases',[]):
                need(x['executedBinarySha256'] is None,'lab-only probe must not claim binary run '+ident)
            else:
                need(x['targetArch'] in binaries and x['executedBinarySha256']==binaries[x['targetArch']],'runtime binary hash not candidate '+ident)
                need(run.get('runtimeProgramArch')==x['targetArch'],'runtime program arch mismatch '+ident)
            need(run.get('hostArch') in ARCH and run.get('executionMode')==x['executionMode'],'runtime architecture/mode absent '+ident)
            need((run['hostArch']==x['targetArch'])==(x['executionMode']=='native_runtime'),'native/emulated classification mismatch '+ident)
            need(type(run.get('imageDigests')) is dict and run['imageDigests'] and all(type(v) is str and re.fullmatch(r'sha256:[a-f0-9]{64}',v) for v in run['imageDigests'].values()) and run.get('isolationReceipt'),'missing/invalid Linux runtime/image/isolation metadata '+ident);artifact(root,run['isolationReceipt'])
        for c in x['commands']:need(c['exitCode']==0,'failed command '+ident);artifact(root,c['output'])
        for a in x['artifacts']:artifact(root,a)
        need(x['assertion']['expected']==plan.get('localAssertionOverrides',{}).get(ident,s['assertion']) and x['assertion']['passed'] is True,'assertion mismatch '+ident)
        need(all(type(v) in (int,float) and math.isfinite(v) and v>=0 for v in x['metrics'].values()),'invalid extra metric '+ident)
        for name,limit in s['metrics'].items():
            v=x['metrics'].get(name);need(type(v) in (int,float) and math.isfinite(v) and v>=0,'bad metric '+name+' '+ident);need(v>=limit if name.startswith('min') else v<=limit,'metric fails '+name+' '+ident)
    need(set(seen)==set(by),'missing cases '+str(sorted(set(by)-set(seen))[:10]))
    # Reports are typed, non-overlapping references. Independent review is recorded, not authenticated by this script.
    kinds=('gateReport','productionResidual','sbom','migrationReport','securityReport','candidateSignatures','reviewReport')
    if plan.get('commercialDeliveryRequired'): kinds+=('commercialReport',)
    refs=[index[k] for k in kinds];need(len({a['path'] for a in refs})==len(kinds) and len({a['sha256'] for a in refs})==len(kinds),'report reuse')
    reports={k:obj(artifact(root,index[k])) for k in kinds}
    for k,rep in reports.items():
        need(rep.get('kind')==k and rep.get('candidateSha256')==candidate and rep.get('designSha256')==design_hash,'report kind/candidate mismatch '+k)
        need(type(rep.get('attachments')) is list and rep['attachments'],'missing report attachments '+k)
        for a in rep['attachments']:artifact(root,a)
    need(reports['gateReport']['gates']=={**{f'M{i}':'PASS_LOCAL' for i in range(9)},'M9':'READY_FOR_REVIEW'},'M gate not ready for final review')
    rev=reports['reviewReport'];need(type(rev.get('reviewer')) is str and rev['reviewer'].strip() and rev['reviewer'] not in operators and rev.get('resultDigests')==seen and rev.get('decision')=='PASS_LOCAL','independent review missing/incomplete')
    need(rev.get('reviewedReportDigests')=={k:index[k]['sha256'] for k in kinds if k!='reviewReport'},'reviewed report digests mismatch')
    for k in ('migrationReport','securityReport','candidateSignatures','sbom'):need(reports[k].get('status')=='PASS_LOCAL','report incomplete '+k)
    if plan.get('commercialDeliveryRequired'):
        with (design_root/'qa/commercial-delivery.csv').open(encoding='utf-8-sig',newline='') as f: rows=list(csv.DictReader(f))
        validate_commercial(root,reports['commercialReport'],seen,plan,rows)
        need(rev.get('commercialReportSha256')==index['commercialReport']['sha256'],'commercial report not independently reviewed')
    residual=reports['productionResidual'].get('items')
    need(type(residual) is list and residual and all(type(x) is dict and x.get('status')=='DEFERRED_EXTERNAL' and type(x.get('condition')) is str and x['condition'].strip() and type(x.get('gap')) is str and x['gap'].strip() for x in residual),'invalid production residual')
    return len(seen)
def main():
    p=argparse.ArgumentParser(description=__doc__);p.add_argument('root',type=Path);p.add_argument('index');a=p.parse_args()
    try:print('EVIDENCE_COVERAGE_OK (not product truth or GA):',validate(a.root,obj(safe(a.root.resolve(),a.index))))
    except Exception as e:print('EVIDENCE_REJECTED:',e,file=sys.stderr);sys.exit(1)
if __name__=='__main__':main()
