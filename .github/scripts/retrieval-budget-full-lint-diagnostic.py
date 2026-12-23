import pathlib,subprocess,os,re,json,sys
root=pathlib.Path('retrieval-budget-evidence')
command=[os.environ['LINT_BINARY'],'run','--new-from-merge-base=9121f3a266021f3d415b8dc4ead003c0a53a2fd2','--max-issues-per-linter=0','--max-same-issues=0','--timeout=12m']
result=subprocess.run(command,cwd=os.environ['BEFORE_LINT_DIR'],stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
(root/'lint-before.log').write_bytes(result.stdout)
(root/'lint-before.exit').write_text(str(result.returncode)+'\n')
text=result.stdout.decode('utf8',errors='replace')
print(text)
found=[]
unexpected=[]
for line in text.splitlines():
 m=re.match(r'(internal/[^:]+):(\d+):(\d+): (.*)',line)
 if m:
  finding=(m[1],int(m[2]),int(m[3]))
  found.append(finding)
  if not ('unused-parameter:' in m[4] and m[4].endswith('(revive)')):unexpected.append(line)
expected={('internal/agent/retrieval_budget_engine_test.go',n,59 if n in [660,1198] else 57) for n in [258,326,463,497,549,660,706,769,1198]}
expected|={('internal/agent/retrieval_stalled_parent_test.go',n,66) for n in [94,135,165]}
expected|={('internal/agent/retrieval_terminal_machine_test.go',n,71) for n in [415,699]}
ok=result.returncode==1 and len(found)==14 and set(found)==expected and not unexpected
(root/'lint-before-diagnostic.json').write_text(json.dumps({'source':'189fb59fb4e6ea452e35e749d4be12a84f94b44e','command':command,'expected_failure':True,'original_exit':result.returncode,'found':found,'unexpected':unexpected,'expected_fourteen_verified':ok},indent=2))
sys.exit(0 if ok else 1)
