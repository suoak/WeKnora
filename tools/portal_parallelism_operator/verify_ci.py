"""Require actual credential-free tests and genuine default exclusion."""
import json
from pathlib import Path
import sys

folder=Path(sys.argv[1])
service={
 'TestPortalParallelismDefaultAndPublicInputsCannotEnable',
 'TestPortalParallelismTrustedNormalBatchOnly',
 'TestPortalParallelismWorkersObserveExactCapCancelAndDrain',
 'TestPortalParallelismStopIsIdempotent'}
router={
 'TestControlledReadPathFlagsRegisterOldMountedConfig',
 'TestControlledReadPathPoolMatchesMain',
 'TestControlledReadPathPoolWindowMeasuresActualWait',
 'TestControlledParallelismSummaryRetainsCoverageAndHashesOnly',
 'TestControlledSQLDriverTransactionReturns','TestControlledSQLDriverDrain',
 'TestControlledSQLDriverAcknowledgments','TestControlledSQLDriverConcurrentCounts',
 'TestControlledSQLDriverObservationHookBoundaries',
 'TestControlledSQLDriverObservationRowsAndErrors',
 'TestControlledSQLDriverObservationCanceledStreamAndReconciliation'}
operator='TestControlledPortalBatchParallelismOperator'
for name, required, skipped in [('service-tests.jsonl',service,set()),
 ('router-tests.jsonl',router,{operator}),('default-tests.jsonl',set(),{operator})]:
 events=[json.loads(line) for line in (folder/name).read_text().splitlines() if line.strip()]
 assert not any(e.get('Action')=='fail' for e in events), name
 outcomes={e['Test']:e['Action'] for e in events if 'Test' in e and e['Action'] in {'pass','skip','fail'}}
 assert all(outcomes.get(test)=='pass' for test in required), (name,outcomes)
 assert {test for test,result in outcomes.items() if result=='skip'}==skipped, name
 assert any(e.get('Action')=='pass' and 'Test' not in e for e in events), name

raw=(folder/'default-packages.json').read_text()
decoder=json.JSONDecoder()
packages=[]
while raw.strip():
 package,end=decoder.raw_decode(raw.lstrip())
 packages.append(package)
 raw=raw.lstrip()[end:]
assert len(packages)==2
excluded={'portal_parallelism_operator.go','portal_parallelism_operator_test.go',
 'portal_parallelism_readonly_binding.go','portal_batch_parallelism_operator_test.go',
 'portal_batch_parallelism_summary_test.go'}
for package in packages:
 included=set(package.get('GoFiles',[])+package.get('TestGoFiles',[])+package.get('XTestGoFiles',[]))
 assert not included.intersection(excluded), included.intersection(excluded)
print(json.dumps({'service_root_pass':len(service),'router_root_pass':len(router),
 'default_exclusion_verified':True,'live_operator_tests_executed':0,
 'expected_operator_skips':2,'production_default_changed':False}))
