#!/usr/bin/env python3
"""Synthetic checker negative controls. No synthetic file is retained as product evidence."""
import copy,json,struct,tempfile,os,sys,shutil
from pathlib import Path
from check_evidence import R,validate,manifest,digest,h,obj,legacy_plan
from jsonschema import ValidationError
with tempfile.TemporaryDirectory() as td:
 root=Path(td)
 def file(name,data):
  p=root/name;p.write_bytes(data if isinstance(data,bytes) else data.encode() if isinstance(data,str) else json.dumps(data,ensure_ascii=False).encode());return {'path':name,'sha256':digest(p)}
 def elf(machine):
  b=bytearray(64);b[:7]=b'\x7fELF\x02\x01\x01';struct.pack_into('<HH',b,16,2,machine);return bytes(b)
 raw=file('raw.log','SYNTHETIC ONLY - no product execution');src=file('historical-source.txt','SYNTHETIC legacy assertion');inv=file('inventory.json',{'file.go':'1'*64});des=manifest(R)
 hist=file('history.json',[{'source':'prior-A','originalId':'T1','sourceArtifact':src,'gate':'M0','environment':'native','targetArch':'any','assertion':'synthetic A','metrics':{}},{'source':'prior-B','originalId':'T1','sourceArtifact':src,'gate':'M0','environment':'native','targetArch':'any','assertion':'synthetic B','metrics':{}}]);assert len(legacy_plan(root,hist))==2
 bins=[{'arch':'amd64','artifact':file('synthetic-amd64.elf',elf(62))},{'arch':'arm64','artifact':file('synthetic-arm64.elf',elf(183))}];m={'profile':'MAC_LAB','designSha256':des,'sourceInventory':inv,'sourceTreeSha256':h(obj(root/'inventory.json')),'historyInventory':hist,'binaries':bins};m['candidateSha256']=h(m);cand=m['candidateSha256'];cm=file('candidate.json',m)
 case={'id':'TEST::S1-soak','parent':'TEST','gate':'M8','environment':'container','targetArch':'amd64','assertion':'synthetic check','metrics':{'minDurationSeconds':100}};plan={'subcases':[case],'requiredWorkloadProfile':{case['id']:'S1'}}
 cases=[case]+legacy_plan(root,hist);results=[];res=[]
 for i,s in enumerate(cases):
  native=s['environment']=='native';arch='not_applicable' if native else 'amd64';binary=None if native else bins[0]['artifact']['sha256'];rid='synthetic'+str(i);wp='not_applicable' if native else 'S1'
  run={'runId':rid,'candidateSha256':cand,'profile':'MAC_LAB','environment':s['environment'],'targetArch':arch,'runtimeOS':'darwin' if native else 'linux','workloadProfile':wp,'executedBinarySha256':binary,'operator':'synthetic-operator','toolVersions':{'tool':'synthetic'},'orbStackVersion':'synthetic','imageDigests':{'test':'sha256:'+'a'*64},'isolationReceipt':raw,'hostArch':'amd64','runtimeProgramArch':'amd64','executionMode':'native_runtime'}
  x={'subcaseId':s['id'],'gate':s['gate'],'scope':'LOCAL_ONLY','status':'PASS_LOCAL','candidateSha256':cand,'designSha256':des,'runId':rid,'runManifest':file('run'+str(i)+'.json',run),'environment':s['environment'],'targetArch':arch,'executionMode':'native_runtime','workloadProfile':wp,'executedBinarySha256':binary,'commands':[{'argv':['synthetic'],'exitCode':0,'output':raw}],'artifacts':[raw],'fixture':'synthetic','assertion':{'expected':s['assertion'],'observed':'synthetic','passed':True},'metrics':s['metrics']};res.append(x);results.append(file('result'+str(i)+'.json',x))
 idx={'version':'3.8-READY','scope':'LOCAL_ONLY','candidateSha256':cand,'designSha256':des,'candidateManifest':cm,'historyInventory':hist,'results':results}
 for k in ('gateReport','productionResidual','sbom','migrationReport','securityReport','candidateSignatures','reviewReport'):
  rep={'kind':k,'candidateSha256':cand,'designSha256':des,'attachments':[raw],'status':'PASS_LOCAL'}
  if k=='gateReport':rep['gates']={**{f'M{i}':'PASS_LOCAL' for i in range(9)},'M9':'READY_FOR_REVIEW'}
  if k=='productionResidual':rep['items']=[{'status':'DEFERRED_EXTERNAL','condition':'synthetic hardware','gap':'synthetic no hardware'}]
  if k=='reviewReport':rep.update(reviewer='synthetic-reviewer',decision='PASS_LOCAL',resultDigests={x['subcaseId']:ref['sha256'] for x,ref in zip(res,results)})
  if k=='reviewReport':rep['reviewedReportDigests']={name:idx[name]['sha256'] for name in ('gateReport','productionResidual','sbom','migrationReport','securityReport','candidateSignatures')}
  idx[k]=file(k+'.json',rep)
 assert validate(root,idx,plan)==3
 count=0
 def bad(index):
  global count
  try:validate(root,index,plan)
  except (ValueError,KeyError,TypeError,ValidationError,FileNotFoundError):count+=1;return
  raise AssertionError('unexpected evidence acceptance')
 def change(field,value):
  x=copy.deepcopy(res[0]);x[field]=value;bad(dict(idx,results=[file('bad.json',x)]+results[1:]))
 for field,value in [('status','FAIL'),('candidateSha256','b'*64),('targetArch','arm64'),('executionMode','cross_build'),('workloadProfile','H2'),('executedBinarySha256','c'*64),('metrics',{'minDurationSeconds':99}),('environment','native'),('assertion',{'expected':'wrong','observed':'synthetic','passed':True}),('artifacts',[{'path':'raw.log','sha256':'0'*64}]),('artifacts',[{'path':'../raw.log','sha256':raw['sha256']}])]:change(field,value)
 bad(dict(idx,results=results[:-1]));bad(dict(idx,results=results+results));bad(dict(idx,designSha256='0'*64));bad(dict(idx,historyInventory=file('other-history.json',[])));bad(dict(idx,reviewReport=idx['sbom']))
 rev=obj(root/'reviewReport.json');rev['reviewer']='synthetic-operator';bad(dict(idx,reviewReport=file('badreview.json',rev)))
 # conflicting runId even if hash and other fields match
 x=copy.deepcopy(res[1]);x['runId']=res[0]['runId'];run=obj(root/'run1.json');run['runId']=x['runId'];x['runManifest']=file('conflict-run.json',run);bad(dict(idx,results=[results[0],file('conflict.json',x),results[2]]))
 # duplicate JSON key or nonfinite value, actual parser
 for data in ['{"x":1,"x":2}','{"x":NaN}','{"x":Infinity}']:
  ref=file('invalid.json',data)
  try:obj(root/ref['path']);raise AssertionError('invalid JSON accepted')
  except ValueError:count+=1
 (root/'link.log').symlink_to(root/'raw.log');change('artifacts',[{'path':'link.log','sha256':raw['sha256']}]);(root/'link.log').unlink()
 os.link(root/'raw.log',root/'hard.log');bad(idx);(root/'hard.log').unlink()
 # actual ELF mismatch with swapped file; hash candidate again, no fake architecture acceptance.
 mm=copy.deepcopy(m);mm.pop('candidateSha256');mm['binaries'][0]['artifact']=bins[1]['artifact'];mm['candidateSha256']=h(mm);bad(dict(idx,candidateSha256=mm['candidateSha256'],candidateManifest=file('wrong-elf.json',mm)))
 # check manifest content, not only digest file
 with tempfile.TemporaryDirectory() as tmp:
  dr=Path(tmp);(dr/'a').write_text('old');(dr/'MANIFEST.sha256').write_text(digest(dr/'a')+'  ./a\n');manifest(dr);(dr/'a').write_text('new')
  try:manifest(dr);raise AssertionError('modified file accepted')
  except ValueError:count+=1
 # New controls: independently sealed reports, prereview state and residual condition.
 for kind in ('migrationReport','securityReport','candidateSignatures','sbom','productionResidual'):
  rr=obj(root/(kind+'.json'));rr['extra']='changed after review';bad(dict(idx,**{kind:file('changed-'+kind+'.json',rr)}))
 rr=obj(root/'gateReport.json');rr['gates']['M9']='PASS_LOCAL';bad(dict(idx,gateReport=file('premature-m9.json',rr)))
 change('metrics',{'minDurationSeconds':100,'unexpected':-1})
 from check_evidence import relpath
 for path in ('/etc/a','../a','a//b','a\\b','a/./b','a\n.txt'):
  try:relpath(path);raise AssertionError('unsafe source path accepted')
  except ValueError:count+=1
 print(f'DESIGN_PASS: synthetic evidence + {count} rejection controls; independent historical IDs and actual manifest/ELF checks (not real executables or product tests).')
