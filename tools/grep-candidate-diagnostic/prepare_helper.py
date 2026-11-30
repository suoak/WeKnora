"""Materialize exactly the N helper and direct-error tests, never service/SQLite."""
from pathlib import Path
ROOT=Path(__file__).resolve().parents[2]
OUT=Path(__file__).resolve().parent/'generated'/'helper'
def prepare():
 OUT.mkdir(parents=True,exist_ok=True)
 for name in ['portal_grep_candidate_diag.go','portal_grep_candidate_diag_direct_test.go']:
  (OUT/name).write_bytes((ROOT/'internal/application/service'/name).read_bytes())
 return OUT
if __name__=='__main__':prepare()
