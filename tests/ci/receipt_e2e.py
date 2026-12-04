#!/usr/bin/env python3
"""Exercise the real aggregate CLI with deliberately incomplete evidence."""
import ast
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
import argparse
parser=argparse.ArgumentParser();parser.add_argument('--output',type=Path,required=True);args=parser.parse_args();OUT=args.output.resolve();OUT.mkdir(parents=True,exist_ok=False)
CONTROL = ROOT / 'tests/ci/control.py'
ENV = os.environ | {'PYTHONDONTWRITEBYTECODE': '1', 'GITHUB_SHA': subprocess.check_output(['git','rev-parse','HEAD'], cwd=ROOT, text=True).strip(), 'GITHUB_RUN_ID': '987654322', 'GITHUB_RUN_ATTEMPT': '3', 'GITHUB_REPOSITORY': 'lazysnail1024/argo-workflows-lsp'}
steps = []
def save(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2))
def run(args, control=CONTROL, cwd=ROOT, env=ENV):
    command = [sys.executable, str(control), *map(str, args)]
    p = subprocess.run(command, cwd=cwd, env=env, capture_output=True, text=True)
    steps.append({'command':command,'cwd':str(cwd),'exitCode':p.returncode,'stdout':p.stdout,'stderr':p.stderr})
    return p.returncode

run_source = (ROOT / 'tests/ci/run.py').read_text()
selections = {n.targets[0].id: ast.literal_eval(n.value) for n in ast.parse(run_source).body if isinstance(n, ast.Assign) and isinstance(n.targets[0], ast.Name) and n.targets[0].id in ('NATIVE', 'EXTENDED')}
native = OUT / 'native-zero-case-evidence'
if native.exists(): shutil.rmtree(native)
plan = native / 'plan.json'
run(['plan','--workflow','native','--output',plan])
value = json.loads(plan.read_text())
for lane in value['selectedLanes']:
    group = lane.split('-')[0]
    names = list(selections['NATIVE']) if group == 'native' else list(selections['EXTENDED'][int(lane.rsplit('-', 1)[1])::3]) if group == 'extended' else ['no-resource-or-mutation-case-executed']
    report = {'identity':value['identity'],'runnerSha256':hashlib.sha256(run_source.encode()).hexdigest(),'pass':True,'tests':[{'name':name,'pass':True,'caseCount':0} for name in names]}
    evidence = native / 'inputs' / lane
    save(evidence / group / 'summary.json',report)
    run(['receipt','--plan',plan,'--lane',lane,'--evidence',evidence,'--output',native/'receipts'/f'{lane}.json'])
save(native/'needs.json',{job:{'result':'success'} for job in value['jobs']})
native_exit = run(['gate','--plan',plan,'--receipts',native/'receipts','--needs',native/'needs.json','--output',native/'gate.json'])

docs_case = OUT / 'fresh-wrapper-old-docs-reports'
docs_repo = docs_case / 'repo'
docs_repo.mkdir(parents=True)
(docs_repo / '.gitignore').write_text('__pycache__/\n')
(docs_repo / 'tests/ci').mkdir(parents=True)
for name in ('control.py', 'selection.py'):
    shutil.copyfile(ROOT / 'tests/ci' / name, docs_repo / 'tests/ci' / name)
(docs_repo / 'README.md').write_text('baseline\n')
git_env = os.environ | {'GIT_AUTHOR_NAME': 'Receipt Control Fixture', 'GIT_AUTHOR_EMAIL': 'fixture@example.invalid',
                        'GIT_COMMITTER_NAME': 'Receipt Control Fixture', 'GIT_COMMITTER_EMAIL': 'fixture@example.invalid'}
def git(*cmd):
    return subprocess.check_output(['git', *cmd], cwd=docs_repo, env=git_env, text=True).strip()
git('init', '-q')
git('add', '.')
git('-c', 'commit.gpgsign=false', 'commit', '-qm', 'Baseline')
base = git('rev-parse', 'HEAD')
(docs_repo / 'README.md').write_text('updated documentation\n')
git('add', 'README.md')
git('-c', 'commit.gpgsign=false', 'commit', '-qm', 'Docs update')
head = git('rev-parse', 'HEAD')
event_path = docs_case / 'pr-event.json'
save(event_path, {'pull_request': {'base': {'sha': base}, 'head': {'sha': head}}})
old_env = ENV | {'GITHUB_EVENT_NAME': 'pull_request', 'GITHUB_EVENT_PATH': str(event_path), 'GITHUB_SHA': head, 'GITHUB_RUN_ATTEMPT': '1'}
new_env = ENV | {'GITHUB_EVENT_NAME': 'pull_request', 'GITHUB_EVENT_PATH': str(event_path), 'GITHUB_SHA': head, 'GITHUB_RUN_ATTEMPT': '3'}
repo_control = docs_repo / 'tests/ci/control.py'
old_plan = docs_case / 'old-plan.json'
run(['plan', '--workflow', 'native', '--output', old_plan], control=repo_control, cwd=docs_repo, env=old_env)
old_evidence = docs_case / 'old-evidence'
run(['docs', '--plan', old_plan, '--output', old_evidence], control=repo_control, cwd=docs_repo, env=old_env)
for path in old_evidence.rglob('*'):
    if path.is_file():
        os.utime(path, ns=(1_000_000_000, 1_000_000_000))
plan = docs_case / 'plan.json'
run(['plan', '--workflow', 'native', '--output', plan], control=repo_control, cwd=docs_repo, env=new_env)
value = json.loads(plan.read_text())
started = docs_case / 'started.json'
run(['start', '--output', started], control=repo_control, cwd=docs_repo, env=new_env)
copied = docs_case / 'copied-evidence'
shutil.copytree(old_evidence, copied)
run(['receipt', '--plan', plan, '--lane', 'docs', '--evidence', copied, '--started', started, '--output', docs_case / 'receipts/docs.json'], control=repo_control, cwd=docs_repo, env=new_env)
save(docs_case / 'needs.json', {job: {'result': 'skipped' if job in value['excludedJobs'] else 'success'} for job in value['jobs']})
docs_exit = run(['gate', '--plan', plan, '--receipts', docs_case / 'receipts', '--needs', docs_case / 'needs.json', '--output', docs_case / 'gate.json'], control=repo_control, cwd=docs_repo, env=new_env)

save(OUT/'report.json',{'purpose':'Verifier controls only; no product tests ran','python':sys.version,'replay':[sys.executable,str(Path(__file__).resolve())],'controlSHA256':hashlib.sha256(CONTROL.read_bytes()).hexdigest(),'assertions':{'nativeZeroCasesMustBeRejected':native_exit!=0,'freshlyWrappedOldDocsReportsMustBeRejected':docs_exit!=0},'steps':steps})
print(json.dumps({'nativeZeroCaseExit':native_exit,'freshWrapperOldDocsExit':docs_exit}))

raise SystemExit(0 if native_exit != 0 and docs_exit != 0 else 1)
