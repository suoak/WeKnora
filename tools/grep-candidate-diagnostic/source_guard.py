"""OPS ONLY / DO NOT MERGE. Exact dispatch identity and canonical Git LF guard."""
from pathlib import Path
import hashlib,json,os,re,subprocess
BASE='de5c031724e0b8679d28dd0af5993a30e8b2e900'
ALLOWED={'.github/workflows/personal-rank-comparison.yml','internal/application/service/portal_grep_candidate_diag.go','internal/application/service/portal_grep_candidate_diag_test.go','internal/application/service/portal_grep_candidate_diag_direct_test.go'}
def validate_identity(expected,event,checkout,event_name):
 if event_name!='workflow_dispatch' or not re.fullmatch('[a-f0-9]{40}',expected or ''):raise ValueError('explicit exact workflow-dispatch SHA required')
 if not expected==event==checkout:raise ValueError('input/event/checkout SHA mismatch')
def main():
 out=Path('n-diagnostic');out.mkdir(exist_ok=True)
 head=subprocess.check_output(['git','rev-parse','HEAD'],text=True).strip()
 expected=os.environ.get('EXPECTED_SOURCE_SHA','');event=os.environ.get('EVENT_SOURCE_SHA','')
 (out/'source-attestation.json').write_text(json.dumps({'expected_sha':expected,'event_sha':event,'checkout_sha':head,'baseline':BASE},indent=2),encoding='utf-8')
 validate_identity(expected,event,head,os.environ.get('GITHUB_EVENT_NAME'))
 subprocess.run(['git','diff','--exit-code'],check=True)
 changes=subprocess.check_output(['git','diff','--name-status',BASE],text=True).splitlines()
 for line in changes:
  status,name=line.split('\t')
  if name=='.github/workflows/personal-rank-comparison.yml':assert status=='M'
  else:assert status=='A' and (name in ALLOWED or name.startswith('tools/grep-candidate-diagnostic/'))
 paths=[Path(name) for name in ALLOWED if Path(name).is_file()]
 paths+=sorted(p for p in Path('tools/grep-candidate-diagnostic').iterdir() if p.is_file())
 inputs={}
 for path in paths:
  rel=path.as_posix();canonical=subprocess.check_output(['git','show',head+':'+rel])
  if b'\r\n' in canonical:raise ValueError('noncanonical Git LF source')
  if path.read_bytes().replace(b'\r\n',b'\n')!=canonical:raise ValueError('worktree/source mismatch')
  inputs[rel]={'canonical_git_lf_sha256':hashlib.sha256(canonical).hexdigest(),'worktree_sha256':hashlib.sha256(path.read_bytes()).hexdigest()}
 (out/'source-inputs.json').write_text(json.dumps({'baseline':BASE,'source':head,'workflow_replacement_explicit':True,'source_inputs':inputs},indent=2),encoding='utf-8')
 (out/'source-sha.txt').write_text(head+'\n',encoding='utf-8')
 print(json.dumps({'source_guard':'PASS','source_inputs':len(inputs),'exact_identity':True}))
if __name__=='__main__':main()
