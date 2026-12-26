import json,sys,collections,pathlib
if sys.argv[1:] == ["pattern"]:
 import re
 names=json.loads(pathlib.Path(__file__).with_name("required-regression-tests.json").read_text(encoding="utf-8"))
 if len(names)!=24 or len(set(names))!=24 or not all(re.fullmatch(r"Test[A-Za-z0-9_]+",n) for n in names):
  raise SystemExit("invalid exact regression manifest")
 print("^("+"|".join(re.escape(n) for n in names)+")$")
 raise SystemExit(0)
mode,path=sys.argv[1:3];events=[]
for line in pathlib.Path(path).read_text().splitlines():
 try:events.append(json.loads(line))
 except json.JSONDecodeError:pass
if mode=="guard":
 message=sys.argv[3]
 assert any(e.get("Action")=="fail" and e.get("Test")=="TestWikiSourceDiagnosticPostgres" for e in events),"guard did not execute/fail the actual test"
 assert any(message in e.get("Output","") for e in events),"guard failed for an unrelated build/runtime reason"
 assert not any(e.get("Action")=="skip" for e in events),"guard skipped"
else:
 assert not any(e.get("Action") in ("skip","fail","build-fail") for e in events),"SKIP/failure forbidden"
 assert not any("no tests to run" in e.get("Output","") for e in events),"empty selection forbidden"
 passed=[e for e in events if e.get("Action")=="pass" and e.get("Test")]
 assert passed,"zero passing tests"
 counts=collections.Counter(e["Package"] for e in passed)
 for package in sys.argv[3:]:assert counts[package]>0,"zero tests for "+package
 if mode=="regression":
  required=json.loads(pathlib.Path(__file__).with_name("required-regression-tests.json").read_text());names={e["Test"] for e in passed}
  assert set(required)<=names,"missing required original regression cases: "+str(set(required)-names)
  top={e["Test"] for e in passed if "/" not in e["Test"]}; assert top==set(required),"unexpected extra top-level regression cases"
print("verified",mode)
