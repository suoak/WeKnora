import json,sys
from pathlib import Path
obj=json.loads(Path(sys.argv[1]).read_text())
files=['portal_grep_candidate_diag.go','portal_grep_candidate_diag_test.go','portal_grep_candidate_diag_direct_test.go']
assert all(f in obj.get('IgnoredGoFiles',[]) for f in files)
assert all(f not in obj.get('GoFiles',[])+obj.get('TestGoFiles',[]) for f in files)
print(json.dumps({'default_ignored':3,'default_active':0}))
