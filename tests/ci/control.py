#!/usr/bin/env python3
"""Small same-run acceptance ledger. It never substitutes for consumer assertions."""
import argparse
import ast
import re
import hashlib
import json
import os
from pathlib import Path
import subprocess
import shutil
import stat
import time
import sys

ROOT = Path(__file__).resolve().parents[2]
PLATFORMS = ['linux/amd64', 'linux/arm64', 'darwin/amd64', 'darwin/arm64', 'windows/amd64']
LANES = {
 'native': [*['native-'+p.replace('/','-') for p in PLATFORMS], *['extended-'+str(n) for n in range(3)], *['resources-'+n for n in ['adversarial','load','index','queries']], *['mutations-'+n for n in ['core','audit','contracts','legacy','resources']]],
}
JOBS={'native':['prepare','ordinary','native','extended','resources','mutations','candidate']}

def sha(path): return hashlib.sha256(Path(path).read_bytes()).hexdigest()
_HEAD_CACHE={}
def git(*args): return subprocess.check_output(['git',*args],cwd=ROOT,text=True).strip()
def _head_sha():
 key=str(ROOT)
 if key not in _HEAD_CACHE:
  _HEAD_CACHE[key]=git('rev-parse','HEAD')
 return _HEAD_CACHE[key]
def save(path,value):
 path=Path(path);path.parent.mkdir(parents=True,exist_ok=True);path.write_bytes((json.dumps(value,indent=2,sort_keys=True)+'\n').encode('utf-8'))
def identity():
 return {'repository':os.environ.get('GITHUB_REPOSITORY','lazysnail1024/argo-workflows-lsp'), 'testedSHA':_head_sha(), 'runID':os.environ.get('GITHUB_RUN_ID','local'), 'attempt':os.environ.get('GITHUB_RUN_ATTEMPT','1')}
def require(ok,message):
 if not ok: raise ValueError(message)
def plan(workflow):
 ident=identity(); require(os.environ.get('GITHUB_SHA',ident['testedSHA'])==ident['testedSHA'],'checkout differs from tested SHA')
 from selection import source_selection
 selected=source_selection(ROOT,os.environ.get('GITHUB_EVENT_PATH'),os.environ.get('GITHUB_EVENT_NAME'))
 docs=selected['selection']=='docs';jobs=[*JOBS[workflow],'selection','docs'];excluded=[job for job in JOBS[workflow] if job!='prepare'] if docs else []
 return {'schemaVersion':1,'planVersion':1,'workflow':workflow,'identity':ident,**selected,'testedSHA':ident['testedSHA'],'selectedLanes':['docs'] if docs else LANES[workflow],'excludedLanes':LANES[workflow] if docs else [],'jobs':jobs,'excludedJobs':excluded}
def validate_plan(value):
 require(value.get('schemaVersion')==1 and value.get('planVersion')==1,'unsupported plan schema')
 require(value==plan(value['workflow']),'plan source/run/attempt or trusted source selection mismatch')

def docs(args):
 value=json.loads(args.plan.read_text());validate_plan(value);require(value['selection']=='docs','docs evidence requires verified docs selection')
 args.output.mkdir(parents=True,exist_ok=False)
 command=['git','diff','--check',value['baseSHA'],value['headSHA'],'--','README.md','DEVELOPMENT.md']
 result=subprocess.run(command,cwd=ROOT,capture_output=True,timeout=20)
 (args.output/'stdout.log').write_bytes(result.stdout);(args.output/'stderr.log').write_bytes(result.stderr)
 save(args.output/'docs.json',{'schemaVersion':1,'executionIdentity':identity(),'planDigest':sha(args.plan),'verifierSha256':sha(Path(__file__)),'command':command,'exitCode':result.returncode,'stdoutSha256':sha(args.output/'stdout.log'),'stderrSha256':sha(args.output/'stderr.log'),'pass':result.returncode==0,'scope':'Documentation whitespace validation; product lanes intentionally excluded'})
 require(result.returncode==0,'documentation whitespace check failed')

def validate_evidence(workflow,lane,evidence):
 if lane=='docs':
  report=json.loads((evidence/'docs.json').read_text());value=plan(workflow)
  require(value['selection']=='docs' and report.get('executionIdentity')==identity(),'stale docs evidence')
  require(report.get('verifierSha256')==sha(Path(__file__)) and report.get('pass') is True and report.get('exitCode')==0,'failed docs validation')
  require(report.get('command')==['git','diff','--check',value['baseSHA'],value['headSHA'],'--','README.md','DEVELOPMENT.md'],'wrong docs validation command')
  for stream in ('stdout','stderr'):require(report.get(stream+'Sha256')==sha(evidence/(stream+'.log')),'missing docs raw evidence')
  return
 if workflow=='native':
  import evidence as original_evidence
  original_evidence.native(lane,evidence)

def generated_payload_path(relative):
 # Known compiler/interpreter scratch and recursive output copies are not
 # consumer inputs. Hidden YAML fixtures are deliberately not filtered.
 parts=relative.parts
 return (any(part in ('.git','__pycache__','.pytest_cache') for part in parts)
         or relative.suffix=='.pyc'
         or parts[0] in ('cache','go-cache','module-cache','tmp','temp','scratch')
         or ('source' in parts and any(part in ('artifacts','build','target') for part in parts[parts.index('source')+1:])))

def material_signature(value, cross_api=False):
 # Windows 3.14 path ctime aliases birthtime while fd ctime is ChangeTime.
 # Normalize only path/fd comparison; same-API mutation checks keep full ctime.
 timestamp=value.st_birthtime_ns if cross_api and os.name=='nt' and hasattr(value,'st_birthtime_ns') else value.st_ctime_ns
 return (value.st_dev,value.st_ino,value.st_size,value.st_mtime_ns,timestamp,
         stat.S_IFMT(value.st_mode) if cross_api else value.st_mode)

def file_link_snapshot(path):
 link=path.lstat();require(stat.S_ISLNK(link.st_mode),'selected file link changed type')
 target=path.stat();require(stat.S_ISREG(target.st_mode),'selected file link no longer refers to a regular file')
 return (material_signature(link),os.readlink(path),material_signature(target))

def snapshot_file_links(files):
 links={}
 for path in files:
  value=path.lstat()
  require(stat.S_ISREG(value.st_mode) or stat.S_ISLNK(value.st_mode),'selected byte material is no longer a regular file')
  if stat.S_ISLNK(value.st_mode):links[path]=file_link_snapshot(path)
 return links

def materialize_files(files,root,payload,evidence,move,links):
 if not move:
  for source in files:
   dest=payload/source.relative_to(root);dest.parent.mkdir(parents=True,exist_ok=True);shutil.copyfile(source,dest)
  return
 # Materialize every already-selected file link before moving any referent.
 # A receipt promises regular-file bytes, not the original fixture's link type.
 # Unselected directory links/FIFOs retain the existing selection semantics.
 for source,selected in links.items():
  require(file_link_snapshot(source)==selected,'selected file link changed before materialization')
  descriptor=os.open(source,os.O_RDONLY|getattr(os,'O_BINARY',0)|getattr(os,'O_NONBLOCK',0))
  try:
   opened=os.fstat(descriptor);target=source.stat()
   require(stat.S_ISREG(opened.st_mode) and material_signature(opened,True)==material_signature(target,True)
           and material_signature(target)==selected[2],'selected referent changed while opening')
   dest=payload/source.relative_to(root);dest.parent.mkdir(parents=True,exist_ok=True)
   digest=hashlib.sha256();size=0
   with dest.open('xb') as output:
    while True:
     data=os.read(descriptor,1024*1024)
     if not data:break
     size+=len(data);require(size<=opened.st_size,'selected referent grew while copying')
     digest.update(data);output.write(data)
   require(size==opened.st_size and digest.hexdigest()==evidence[source.relative_to(root).as_posix()],
           'selected link bytes differ from validated evidence')
   require(material_signature(os.fstat(descriptor))==material_signature(opened)
           and file_link_snapshot(source)==selected,'selected file link changed while copying')
  finally:os.close(descriptor)
 for source,selected in links.items():require(file_link_snapshot(source)==selected,'selected file link changed after copying')
 for source,selected in links.items():
  require(material_signature(source.lstat())==selected[0] and os.readlink(source)==selected[1],
          'selected file link changed before transfer')
  source.unlink()
 for source in files:
  if source in links:continue
  require(stat.S_ISREG(source.lstat().st_mode),'selected regular material changed type')
  dest=payload/source.relative_to(root);dest.parent.mkdir(parents=True,exist_ok=True);shutil.move(str(source),str(dest))

def receipt(args):
 value=json.loads(args.plan.read_text());validate_plan(value)
 require(args.lane in value['selectedLanes'],'unselected lane')
 require(args.evidence.resolve() not in args.output.resolve().parents,'receipt output must be outside its evidence tree')
 files=[p for p in args.evidence.rglob('*') if p.is_file() and not generated_payload_path(p.relative_to(args.evidence))]
 links=snapshot_file_links(files)
 if value['workflow']!='native' or value['selection']=='docs':
  started=json.loads(args.started.read_text());require(started.get('identity')==identity(),'stale job launch identity')
  require(all(p.stat().st_mtime_ns>=started['startedNs'] for p in files),'report predates this execution')
 require(files,'missing lane evidence')
 validate_evidence(value['workflow'],args.lane,args.evidence)
 evidence={p.relative_to(args.evidence).as_posix():sha(p) for p in files}
 payload=args.output.parent/('payload-'+args.lane)
 require(not args.output.exists() and not payload.exists(),'refusing old lane receipt')
 if args.move_payload:
  require(value['workflow']=='native','payload transfer is restricted to native lanes')
 materialize_files(files,args.evidence,payload,evidence,args.move_payload,links)
 save(args.output,{'schemaVersion':1,'lane':args.lane,'identity':identity(),'planDigest':sha(args.plan),'evidence':evidence,'executionStart':json.loads(args.started.read_text()) if args.started else None,'pass':True})

def gate(args):
 value=json.loads(args.plan.read_text());validate_plan(value)
 needs=json.loads(args.needs.read_text()) if args.needs else json.loads(os.environ['RESULTS'])
 require(set(needs)==set(value['jobs']),'missing or unexpected dependency')
 require(all(v.get('result')==('skipped' if k in value['excludedJobs'] else 'success') for k,v in needs.items()),'selected dependency failed, cancelled or skipped; excluded dependency unexpectedly ran')
 paths=[p for p in args.receipts.rglob('*.json') if not any(part.startswith('payload-') for part in p.parts)]
 rows=[json.loads(p.read_text()) for p in paths]
 require(sorted(r.get('lane','') for r in rows)==sorted(value['selectedLanes']),'missing or duplicate lane receipt')
 for row,path in zip(rows,paths):
  require(row.get('schemaVersion')==1,'unsupported receipt schema')
  require(row.get('identity')==identity(),'receipt source/run/attempt mismatch')
  require(row.get('planDigest')==sha(args.plan),'receipt plan mismatch')
  require(row.get('pass') is True and bool(row.get('evidence')),'missing successful evidence')
  for relative,digest in row['evidence'].items():
   target=path.parent/('payload-'+row['lane'])/relative
   require(not Path(relative).is_absolute() and '..' not in Path(relative).parts,'unsafe evidence path')
   require(target.is_file() and sha(target)==digest,'missing or changed consumer evidence')
  if value['workflow']!='native' or value['selection']=='docs':
   require(row.get('executionStart',{}).get('identity')==identity(),'stale job execution receipt')
  validate_evidence(value['workflow'],row['lane'],path.parent/('payload-'+row['lane']))
  if row['lane']=='docs':require(json.loads((path.parent/('payload-docs')/'docs.json').read_text()).get('planDigest')==sha(args.plan),'docs plan digest mismatch')
 save(args.output,{'schemaVersion':1,'identity':identity(),'planDigest':sha(args.plan),'lanes':value['selectedLanes'],'pass':True})

def baseline(args):
 import run
 frozen=ast.parse(git('show','HEAD:tests/ci/run.py'))
 selections={node.targets[0].id:ast.literal_eval(node.value) for node in frozen.body if isinstance(node,ast.Assign) and isinstance(node.targets[0],ast.Name) and node.targets[0].id in ('NATIVE','EXTENDED')}
 resource_source=git('show','HEAD:tests/ci/resources.py')
 resource_scripts=sorted(set(re.findall(r'"(wf-[a-z0-9-]+)"',resource_source)))
 files=['tests/ci/contracts.json','tests/ci/resources.py','tests/ci/run.py','.github/workflows/native.yml']
 save(args.output,{'schemaVersion':1,'sourceCommit':git('rev-parse','HEAD'),'sourceTree':git('rev-parse','HEAD^{tree}'),'lanes':LANES,'nativeConsumers':selections['NATIVE'],'extendedConsumers':selections['EXTENDED'],'mutations':{n:run.mutation_selection(n) for n in ['core','audit','contracts','legacy','resources']},'contracts':json.loads(git('show','HEAD:'+files[0])),'inputs':{f:hashlib.sha256(subprocess.check_output(['git','show','HEAD:'+f],cwd=ROOT)).hexdigest() for f in files},'frozenResourceSource':resource_source,'resourceConsumerSources':{name:git('show','HEAD:tests/e2e/'+name+'.py') for name in resource_scripts if (ROOT/'tests/e2e'/ (name+'.py')).is_file()},'timingSamples':[],'timingStatus':'not collected; hosted baseline matrix required','resourceContractSource':'tests/ci/resources.py; retained verbatim by digest'})

def main():
 p=argparse.ArgumentParser();sub=p.add_subparsers(dest='action',required=True)
 s=sub.add_parser('plan');s.add_argument('--workflow',choices=LANES,required=True)
 s=sub.add_parser('baseline')
 s=sub.add_parser('start')
 s=sub.add_parser('docs');s.add_argument('--plan',type=Path,required=True)
 s=sub.add_parser('receipt');s.add_argument('--plan',type=Path,required=True);s.add_argument('--lane',required=True);s.add_argument('--evidence',type=Path,required=True);s.add_argument('--started',type=Path);s.add_argument('--move-payload',action='store_true')
 s=sub.add_parser('gate');s.add_argument('--plan',type=Path,required=True);s.add_argument('--receipts',type=Path,required=True);s.add_argument('--needs',type=Path)
 for s in sub.choices.values():s.add_argument('--output',type=Path,required=True)
 a=p.parse_args()
 try:
  if a.action=='start':save(a.output,{'schemaVersion':1,'identity':identity(),'startedNs':time.time_ns()})
  elif a.action=='plan':save(a.output,plan(a.workflow))
  else:globals()[a.action](a)
 except Exception as e:
  save(a.output/'error.json' if a.action=='docs' else a.output,{'pass':False,'error':str(e)});print(str(e),file=sys.stderr);return 1
 return 0
if __name__=='__main__':raise SystemExit(main())
