"""Run source-pinned retention tests in owned, isolated Linux/PG containers.

Never connects to an existing database or removes existing containers/tasks.
The new containers are stopped after testing and retained for inspection.
"""
import argparse
import hashlib
import importlib.util
import json
from pathlib import Path
import subprocess

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("test_host", ROOT / "scripts/ops/upstream_v091_test_host.py")
host = importlib.util.module_from_spec(spec)
spec.loader.exec_module(host)

WORKER = r'''
import datetime,hashlib,json,os,pathlib,re,shutil,socket,subprocess,tarfile,time
assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000
root=pathlib.Path(ROOT)
assert root.resolve()==root and root.stat().st_uid==os.geteuid()
namespace={'__name__':'asset_resource_guard'}
exec(GUARD,namespace)
label='knowhub.asset-retention-test'
prefix=('knowhub-asset-application-' if APPLICATION else 'knowhub-asset-retention-')+SHA[:12]+'-'+ATTEMPT
pg=prefix+'-pg';runner=prefix+'-go';network=prefix+'-net'
result={'source_sha':SHA,'scope':('isolated application-service business integration; not application E2E' if APPLICATION else 'isolated test-host PostgreSQL/SQLite retention integration; not application E2E'),
 'admission':None,'started_utc':datetime.datetime.now(datetime.timezone.utc).isoformat(),
 'status':'RUNNING','created_containers':[],
 'runner_sha256':hashlib.sha256(pathlib.Path(__file__).read_bytes()).hexdigest()}
if PARENT_LOCKS:
 result['scope']='focused native PostgreSQL parent-lock and savepoint regression; not full application acceptance'
 result['test_selection']='parent-locks'
if METADATA_SQL:
 result['scope']='focused native metadata SQL and snapshot regression; not full application acceptance'
 result['test_selection']='metadata-sql'
if METADATA_LIFECYCLE:
 result['scope']='focused genuine-seal PostgreSQL lifecycle and mounted read regression; not full application acceptance'
 result['test_selection']='metadata-lifecycle'
if METADATA_SEARCH_PLAN:
 result['scope']='private PostgreSQL search classification and index/TOAST measurement; not application acceptance'
 result['test_selection']='metadata-search-plan'
 result['search_measurement_batch']=METADATA_SEARCH_BATCH
 if METADATA_SEARCH_BATCH=='upper-and-density':
  result['expected_probe_profiles']=['compressible_control_20000','entropy_100000_canonical_false_r_0',
   'entropy_20000_r_4097','entropy_20000_r_3000_byte_cliff',
   'entropy_20000_external_markdown_25pct','entropy_20000_gfm_100pct']
 else:
  result['expected_probe_profiles']=['compressible_control_20000']+[
   f'entropy_{n}_canonical_{str(canonical).lower()}_r_{r}'
   for n in [20000,40000,100000] for canonical in [False,True] for r in [0,1,50,500]]+[
   'entropy_20000_external_markdown_sparse_500','entropy_20000_gfm_sparse_500',
   'entropy_20000_r_4097','entropy_20000_r_3000_byte_cliff',
   'entropy_20000_external_markdown_25pct','entropy_20000_gfm_100pct']
if SOURCE_FROM_ATTEMPT:result['source_archive_from_attempt']=SOURCE_FROM_ATTEMPT
def save():
 temp=root/'result.next.json';temp.write_text(json.dumps(result,indent=2));temp.replace(root/'result.json')
def run(argv,timeout=30):
 p=subprocess.run(argv,capture_output=True,text=True,timeout=timeout)
 if p.returncode:raise RuntimeError('owned test command failed: '+argv[1]+' exit='+str(p.returncode))
 return p.stdout.strip()
def image(tag):
 rows=json.loads(run(['docker','image','inspect',tag]))
 return rows[0]['Id']
def assert_owned(name):
 row=json.loads(run(['docker','inspect',name]))[0]
 assert row['Config']['Labels'].get(label)==SHA
 return row
save()
created=[]
try:
 lease=namespace['acquire_execution_lease'](PARENT)
 # Large-row owner predicates exceeded the old 512 MiB PG container limit
 # (0b96ca58a: backend SIGKILL and cgroup oom_kill=1). Reserve the full bounded
 # Go+PG budget without changing any host pressure or reserve thresholds.
 result['admission']=namespace['require_admission']('start',12*1024**3 if APPLICATION else 3*1024**3,7*1024**3 if APPLICATION else 3*1024**3)
 if run(['docker','ps','-q','--filter','label='+label]):
  raise RuntimeError('another isolated retention test is active')
 save()
 archive=root/'source.tar'
 assert hashlib.sha256(archive.read_bytes()).hexdigest()==ARCHIVE_SHA
 source=root/'source';source.mkdir()
 with tarfile.open(archive) as package:
  for entry in package.getmembers():
   assert entry.isfile() or entry.isdir()
   assert not entry.name.startswith('/') and '..' not in pathlib.PurePosixPath(entry.name).parts
   assert os.path.commonpath([str(source),str((source/entry.name).resolve())])==str(source)
  # Copy only prevalidated bytes, never tar links, modes or device metadata.
  for entry in package.getmembers():
   destination=source/entry.name
   if entry.isdir():destination.mkdir(parents=True,exist_ok=True)
   else:
    destination.parent.mkdir(parents=True,exist_ok=True)
    with package.extractfile(entry) as content,destination.open('xb') as output:
     shutil.copyfileobj(content,output)
 go_image=image('golang:1.26-bookworm');pg_image=image('paradedb/paradedb:v0.22.2-pg17')
 result.update(go_image=go_image,postgres_image=pg_image)
 # Read public module archives from a stopped SDK container, never execute it.
 # The new Go process still verifies archives against the pinned go.sum.
 donor='knowhub-ingestion-d72f173c5-build-retry1'
 donor_info=json.loads(run(['docker','inspect',donor]))[0]
 assert not donor_info['State']['Running']
 assert donor_info['Image']=='sha256:2b63ff41b02b21d7b302c2d3ba6b4ab43990181fc7d2221585d2cfa5161553fb'
 result['module_cache_source_image']=donor_info['Image']
 versions=dict(re.findall(r'^\s*([a-z0-9./-]+)\s+(v[0-9][a-zA-Z0-9.+-]*)',
  (source/'go.mod').read_text(),re.M))
 modules=['gorm.io/gorm','gorm.io/driver/postgres','gorm.io/driver/sqlite','github.com/google/uuid',
  'github.com/jackc/pgx/v5','github.com/jackc/pgpassfile','github.com/jackc/pgservicefile',
  'github.com/jackc/puddle/v2','github.com/jinzhu/inflection','github.com/jinzhu/now',
  'github.com/mattn/go-sqlite3','golang.org/x/crypto','golang.org/x/sync','golang.org/x/text',
  'golang.org/x/sys','github.com/stretchr/testify','github.com/davecgh/go-spew',
  'github.com/pmezard/go-difflib','gopkg.in/yaml.v3']
 cache_root=root
 if CACHE_FROM:
  assert APPLICATION and len(CACHE_FROM)==40 and all(c in '0123456789abcdef' for c in CACHE_FROM)
  cache_root=pathlib.Path(PARENT)/('asset-application-'+CACHE_FROM[:12]+'-attempt-1')
  assert cache_root.resolve()==cache_root and cache_root.stat().st_uid==os.geteuid()
  prior=json.loads((cache_root/'result.json').read_text())
  assert prior['source_sha']==CACHE_FROM and prior['status'] in ['PASS','FAIL']
  for name in prior['created_containers']:
   info=json.loads(run(['docker','inspect',name]))[0]
   assert info['Config']['Labels'].get(label)==CACHE_FROM and not info['State']['Running']
  result['build_cache_source_sha']=CACHE_FROM
 proxy=cache_root/'module-proxy'
 if not CACHE_FROM:proxy.mkdir()
 if APPLICATION and not CACHE_FROM:
  run(['docker','cp',donor+':/go/pkg/mod/cache/download/.',str(proxy)],300)
 for module in ([] if APPLICATION else modules):
  version=versions[module]
  destination=proxy/module/'@v';destination.mkdir(parents=True,exist_ok=True)
  for extension in ['.mod','.info','.zip']:
   name=version+extension
   run(['docker','cp',donor+':/go/pkg/mod/cache/download/'+module+'/@v/'+name,str(destination/name)],30)
 if NETWORK_FROM:
  assert APPLICATION and NETWORK_FROM==CACHE_FROM
  network='knowhub-asset-application-'+NETWORK_FROM[:12]+'-1-net'
  retained=json.loads(run(['docker','network','inspect',network]))[0]
  assert retained['Internal'] and retained['Labels'].get(label)==NETWORK_FROM
  # Reuse only a prior owned synthetic-test network. The execution lease
  # prevents concurrent runners; no historical container, queue or volume is
  # removed to make room in Docker's finite default address pool.
  for identifier in retained.get('Containers',{}):
   attached=json.loads(run(['docker','inspect',identifier]))[0]
   assert attached['Config']['Labels'].get(label)==NETWORK_FROM
   assert not attached['State']['Running'] and attached['HostConfig']['RestartPolicy']['Name']=='no'
  result['network_reused_from_sha']=NETWORK_FROM
 else:
  run(['docker','network','create','--internal','--label',label+'='+SHA,network])
 result['network_name']=network
 result['network_internal']=json.loads(run(['docker','network','inspect',network]))[0]['Internal']
 assert result['network_internal']
 run(['docker','run','-d','--name',pg,'--label',label+'='+SHA,'--network',network,
  '--memory',('2g' if APPLICATION else '512m'),'--memory-swap',('2g' if APPLICATION else '512m'),
  '--cpus','1','--pids-limit','256',
  '-e','POSTGRES_USER=asset_test','-e','POSTGRES_PASSWORD=synthetic-test-password',
  '-e','POSTGRES_DB=asset_journal_test',pg_image])
 created.append(pg);result['created_containers']=created[:];save()
 for attempt in range(30):
  check=subprocess.run(['docker','exec',pg,'pg_isready','-U','asset_test','-d','asset_journal_test'],
   capture_output=True,timeout=5)
  if check.returncode==0:break
  time.sleep(1)
 else:raise RuntimeError('isolated postgres readiness failed')
 if APPLICATION:
  # Existing Wiki fixtures require this exact disposable admin database name
  # and create/drop only their own synthetic child databases in this container.
  run(['docker','exec',pg,'createdb','-U','asset_test','feishu_atomic_test'])
  run(['docker','exec',pg,'createdb','-U','asset_test','weknora_evaluation_dataset_test'])
  run(['docker','exec',pg,'psql','-X','-U','asset_test','-d','weknora_evaluation_dataset_test',
   '-v','ON_ERROR_STOP=1','-c','CREATE EXTENSION IF NOT EXISTS vector'])
  result['wiki_selection_native']=True;save()
 if not CACHE_FROM:
  (cache_root/'go-cache').mkdir();(cache_root/'go-mod').mkdir()
 include=root/'ci-includes';include.mkdir()
 if APPLICATION:
  import zipfile
  archive=proxy/'github.com/mattn/go-sqlite3/@v'/(versions['github.com/mattn/go-sqlite3']+'.zip')
  with zipfile.ZipFile(archive) as z:
   for basename in ['sqlite3-binding.h','sqlite3ext.h']:
    entries=[n for n in z.namelist() if n.endswith('/'+basename)]
    assert len(entries)==1
    (include/('sqlite3.h' if basename=='sqlite3-binding.h' else basename)).write_bytes(z.read(entries[0]))
 command=['docker','run','--name',runner,'--label',label+'='+SHA,'--network',network,
  '--memory',('4g' if APPLICATION else '2g'),'--memory-swap',('4g' if APPLICATION else '2g'),'--cpus','2','--pids-limit','512',
  '-e','GOMAXPROCS=2','-e','GOTOOLCHAIN=local','-e','GOSUMDB=sum.golang.org',
  '-e','GOPROXY=file:///module-proxy','-e','CGO_CFLAGS=-I/ci-includes',
  '-v',str(include)+':/ci-includes:ro',
  '-e','KNOWHUB_ASSET_JOURNAL_TEST_DSN=postgres://asset_test:synthetic-test-password@'+pg+
   ':5432/asset_journal_test?sslmode=disable',
  '-e','WIKI_HISTORY_POSTGRES_DSN=postgres://asset_test:synthetic-test-password@'+pg+
   ':5432/asset_journal_test?sslmode=disable',
  '-e','WIKI_FOLDER_POSTGRES_DSN=postgres://asset_test:synthetic-test-password@'+pg+
   ':5432/asset_journal_test?sslmode=disable',
  '-e','SYNC_EXECUTION_POSTGRES_DSN=postgres://asset_test:synthetic-test-password@'+pg+
   ':5432/'+('weknora_evaluation_dataset_test' if APPLICATION else 'asset_journal_test')+'?sslmode=disable',
  '-e','SYNC_EXECUTION_POSTGRES_PUBLIC_EXTENSIONS=1','-e','REQUIRE_SYNC_EXECUTION_POSTGRES=1',
  '-e','WEKNORA_REPOSITORY_TEST_POSTGRES_DSN=postgres://asset_test:synthetic-test-password@'+pg+
   ':5432/asset_journal_test?sslmode=disable',
  '-e','WIKI_SELECTION_NATIVE_TEST='+('true' if APPLICATION else 'false'),
  '-e','WIKI_SEARCH_PARTITION_PROBE='+('true' if METADATA_SEARCH_PLAN else 'false'),
  '-e','WIKI_SEARCH_PARTITION_BATCH='+METADATA_SEARCH_BATCH,
  '-e','FEISHU_LEGACY_TEST_DSN=postgres://asset_test:synthetic-test-password@'+pg+
   ':5432/feishu_atomic_test?sslmode=disable',
  '-v',str(source)+':/src:ro','-v',str(proxy)+':/module-proxy:ro',
  '-v',str(cache_root/'go-cache')+':/root/.cache/go-build',
  '-v',str(cache_root/'go-mod')+':/go/pkg/mod','-w','/src',go_image,
  # The full application selection now includes the live machine-authority
  # matrix. Its successful sequential cases consumed the old 10-minute package
  # budget before the final PG fixture started (1d1b6cf37 attempt 2). Retain all
  # assertions and resource caps; bound the expanded package independently of
  # the outer compile-and-run deadline.
  'go','test','-json','-race','-p=2','-count=1','-timeout=20m']
 if METADATA_SEARCH_PLAN:
  command+=['-run','^TestWikiSearchPartitionPostgresProbe$','./internal/application/repository']
 elif METADATA_LIFECYCLE:
  command+=['-run','^(TestWikiMetadataGenuineLegacySealRecapturePostgres|TestWikiAssetInteractiveProjectionRetainsSealAndHealthyEndpoints|TestWikiAssetInteractiveMountedRealPublicationPostgres|TestWikiAssetLocalBrowserHeldProjectionMountedPostgres|TestWikiMetadataBrowserProjectionGORMOuterAlias|TestWikiBrowserSnapshotPostgresStatistics|TestWikiAssetInteractiveSealedProducerClosurePostgres)$',
   './internal/application/repository','./internal/application/service','./internal/handler']
 elif METADATA_SQL:
  command+=['-run','^(TestWikiAssetMetadata|TestWikiMetadata|TestWikiPublishedNullExtraction|TestAssetWikiExplicitProjectionPredicate)',
   './internal/types']
 elif PARENT_LOCKS:
  command+=['-run','^TestAsset(ExactParent|OrdinaryFailure|OrdinaryRouting|OrdinarySuperseded|ExactChunk|WorkspaceSnapshot|OrdinaryWriter)',
   './internal/types','./internal/application/repository']
 elif APPLICATION:
  command+=['-run','^(TestAsset|TestCopyAdmission|TestMoveAdmission|TestResourceAuthorization|TestResourceGovernance|TestResourceOperations|TestResolveKB|TestWeb|TestKnowledgeScope|TestWikiAsset|TestWikiMetadata|TestWikiInteractive|TestWikiFreshMetadata|TestWikiPublishedSourceRefresh|TestWikiPublishedNullExtraction|TestWikiLint|TestWikiIndex|TestWikiReadIndex|TestWikiReadAuthority|TestWikiReadSharedScope|TestWikiReadIdentity|TestWikiProducer|TestParseProducerSources|TestProducerSources|TestRetainWikiContributions|TestWikiManualSealParity|TestWikiPersonalSnapshot|TestWikiSharedSnapshot|TestPortalWiki|TestEnterpriseWikiPolicyAffinity|TestEnterpriseAccount|TestWikiSQLite|TestWikiBrowserSnapshot|TestWikiSelected|TestWikiRecoveryAndPageRefresh|TestWikiBrowserRead|TestWikiFinalizeProofPreflight|TestResourceGrant|TestMachineGrant|TestRegistered|TestResourceCatalogFileService|TestPresignedFile|TestLegacyWebResourceHashInit|TestInitializeLegacyContentHash|TestHashLegacyResource|TestFileServiceResolver|TestMCPResourceURLs|TestOrdinaryEmbeddingServicePostgres|TestDeadLetterCallbackRespectsSupersededAttempt|TestProcessingFailureCallbackDoesNotFollowMovedDocuments|TestWikiProductionConfluence|TestWikiDerivedRefresh|TestWikiSinglePageRefreshPostgres|TestWikiDocumentSelection(BrowserKeeps|ProductionReadGuards)|TestWikiInputTracePostgresDurableMap|TestBuildContainerDependencyGraph|TestRouterWiring)',
   './internal/application/service','./internal/application/service/file','./internal/application/repository',
   './internal/application/access','./internal/types','./internal/container',
   './internal/agent/tools','./internal/router','./internal/handler','./internal/handler/session','./internal/mcpserver',
   './internal/storageurl','./internal/assetlifecycle/...']
 else:
  command+=['./internal/assetlifecycle/...']
 created.append(runner);result['created_containers']=created[:];save()
 with (root/'tests.jsonl').open('xb') as log:
  completed=subprocess.run(command,stdout=log,stderr=subprocess.STDOUT,timeout=1800)
 result['test_exit_code']=completed.returncode
 result['test_log_sha256']=hashlib.sha256((root/'tests.jsonl').read_bytes()).hexdigest()
 events=[]
 for line in (root/'tests.jsonl').read_text().splitlines():
  try:event=json.loads(line)
  except ValueError:continue
  if event.get('Test') and event.get('Action') in ['pass','fail','skip']:events.append(event)
 result['test_event_counts']={action:sum(e['Action']==action for e in events) for action in ['pass','fail','skip']}
 result['skipped_tests']=[e['Test'] for e in events if e['Action']=='skip']
 result['tests_status']=('PARTIAL' if result['skipped_tests'] else 'PASS') if completed.returncode==0 else 'FAIL'
 if METADATA_SEARCH_PLAN:
  probe_prefix='TestWikiSearchPartitionPostgresProbe/'
  observed={e['Test'][len(probe_prefix):] for e in events if e['Test'].startswith(probe_prefix)}
  passed={e['Test'][len(probe_prefix):] for e in events if e['Action']=='pass' and e['Test'].startswith(probe_prefix)}
  expected=set(result['expected_probe_profiles'])
  result['missing_probe_profiles']=sorted(expected-passed)
  result['unexpected_probe_profiles']=sorted(observed-expected)
  if result['missing_probe_profiles'] or result['unexpected_probe_profiles']:
   result['tests_status']='FAIL'
 if not events and completed.returncode==0:
  result['tests_status']='FAIL';result['no_test_events']=True
 result['status']='RUNNING' if BUILD_APP and result['tests_status']=='PASS' else result['tests_status']
 if BUILD_APP and result['tests_status']=='PASS':
  # Copy only the public parser implementation from the stopped SDK donor.
  # The native archive is usable only when every bridge/header/Rust source
  # matches this source-pinned checkout; do not drop the AnyDoc build tag.
  native=root/'anydoc-sdk';native.mkdir()
  for current in (source/'third_party/anydoc-go').rglob('*'):
   if current.is_file() and (current.suffix in ['.go','.h','.rs'] or current.name in ['go.mod','Cargo.toml','Cargo.lock']):
    relative=current.relative_to(source/'third_party/anydoc-go')
    previous=native/relative;previous.parent.mkdir(parents=True,exist_ok=True)
    run(['docker','cp',donor+':/source/third_party/anydoc-go/'+relative.as_posix(),str(previous)],30)
    assert previous.is_file() and previous.read_bytes()==current.read_bytes()
  library=native/'lib/linux_amd64_gnu/libanydoc_go.a'
  library.parent.mkdir(parents=True,exist_ok=True)
  run(['docker','cp',donor+':/source/third_party/anydoc-go/lib/linux_amd64_gnu/libanydoc_go.a',str(library)],120)
  assert library.is_file() and library.stat().st_size>1024**2
  result['anydoc_archive_sha256']=hashlib.sha256(library.read_bytes()).hexdigest()
  # Prepare only the empty overlay mountpoint in this owned extraction before
  # binding the checkout read-only; tracked source bytes remain unchanged.
  (source/'third_party/anydoc-go/lib').mkdir(parents=True,exist_ok=True)
  output=root/'application-build';output.mkdir()
  build=prefix+'-build'
  build_command=['docker','run','--name',build,'--label',label+'='+SHA,'--network',network,
   '--memory','4g','--memory-swap','4g','--cpus','2','--pids-limit','512',
   '-e','GOMAXPROCS=2','-e','GOTOOLCHAIN=local','-e','GOSUMDB=sum.golang.org',
   '-e','GOPROXY=file:///module-proxy','-e','CGO_CFLAGS=-I/ci-includes',
   '-v',str(source)+':/src:ro','-v',str(proxy)+':/module-proxy:ro',
   '-v',str(include)+':/ci-includes:ro',
   '-v',str(native/'lib')+':/src/third_party/anydoc-go/lib:ro',
   '-v',str(cache_root/'go-cache')+':/root/.cache/go-build',
   '-v',str(cache_root/'go-mod')+':/go/pkg/mod','-v',str(output)+':/out','-w','/src',go_image,
   'go','build','-p=2','-tags=anydoc','-ldflags=-X github.com/Tencent/WeKnora/internal/handler.CommitID='+SHA+
    ' -X github.com/Tencent/WeKnora/internal/handler.Version=asset-p0-test',
   '-o','/out/WeKnora','./cmd/server']
  created.append(build);result['created_containers']=created[:];save()
  with (root/'application-build.log').open('xb') as log:
   built=subprocess.run(build_command,stdout=log,stderr=subprocess.STDOUT,timeout=1200)
  result['application_build_exit_code']=built.returncode
  result['status']='PASS' if built.returncode==0 else 'FAIL'
  if built.returncode==0:
   result['application_binary_sha256']=hashlib.sha256((output/'WeKnora').read_bytes()).hexdigest()
   result['application_build_tags']=['anydoc']

except BaseException as error:
 result['status']='FAIL';result['error_type']=type(error).__name__
 if isinstance(error,RuntimeError):result['reason']=str(error)
finally:
 result['stopped']=[]
 for name in reversed(created):
  try:
   row=assert_owned(name)
   if row['State']['Running']:run(['docker','stop','--time','15',name],30)
   result['stopped'].append(name)
  except Exception as error:
   result.setdefault('stop_errors',[]).append({'name':name,'error_type':type(error).__name__})
 if result.get('stop_errors'):result['status']='FAIL'
 result['finished_utc']=datetime.datetime.now(datetime.timezone.utc).isoformat();save()
'''


def target(sha, attempt, application=False):
    if len(sha) != 40 or any(c not in "0123456789abcdef" for c in sha):
        raise ValueError("exact source SHA required")
    if not attempt.isdecimal() or not 1 <= int(attempt) <= 999:
        raise ValueError("bounded numeric attempt required")
    return host.PARENT + ("/asset-application-" if application else "/asset-retention-") + sha[:12] + "-attempt-" + attempt


def start(sha, attempt, application=False, cache_from="", build_app=False, network_from="", source_from_attempt="",
          parent_locks=False, metadata_sql=False, metadata_lifecycle=False, metadata_search_plan=False,
          metadata_search_batch="all"):
    if metadata_search_batch not in {"all", "upper-and-density"} or (metadata_search_batch != "all" and not metadata_search_plan):
        raise ValueError("private search batch requires the explicit search measurement mode")
    if build_app and not application:
        raise ValueError("application build requires application tests")
    if parent_locks and (not application or build_app):
        raise ValueError("focused parent tests require application sources and cannot approve an application build")
    if metadata_sql and (not application or build_app or parent_locks):
        raise ValueError("focused metadata tests require application sources and cannot approve a build or full suite")
    if metadata_lifecycle and (not application or build_app or parent_locks or metadata_sql):
        raise ValueError("focused lifecycle tests require application sources and a separate non-build selection")
    if metadata_search_plan and (not application or build_app or parent_locks or metadata_sql or metadata_lifecycle):
        raise ValueError("private search measurements require application sources and a separate non-build selection")
    if cache_from:
        target(cache_from, "1", True)
        if not application:
            raise ValueError("application build cache only")
    if network_from and (not application or network_from != cache_from):
        raise ValueError("network reuse requires the same verified owned application cache SHA")
    remote = target(sha, attempt, application)
    previous = target(sha, source_from_attempt, application) if source_from_attempt else ""
    if previous == remote:
        raise ValueError("source reuse requires a distinct attempt")
    local = ROOT / "docs/development/knowledge-asset-protection/evidence/local"
    local.mkdir(exist_ok=True, parents=True)
    archive = local / ("retention-" + sha + ".tar")
    # tarfile.open auto-detects gzip. Preserve the pinned archive digest and
    # extraction checks while reducing staging space; admission is unchanged.
    subprocess.run(["git", "-c", "core.autocrlf=false", "archive", "--format=tar.gz", "--output=" + str(archive), sha,
                    * ([] if application else ["go.mod", "go.sum", "internal/assetlifecycle", "migrations", "third_party/anydoc-go"])],
                   cwd=ROOT, check=True)
    archive_hash = hashlib.sha256(archive.read_bytes()).hexdigest()
    worker = ("ROOT=" + repr(remote) + "\nSHA=" + repr(sha) + "\nATTEMPT=" + repr(attempt)
              + "\nPARENT=" + repr(host.PARENT)
              + "\nAPPLICATION=" + repr(application) + "\nCACHE_FROM=" + repr(cache_from)
              + "\nBUILD_APP=" + repr(build_app)
              + "\nPARENT_LOCKS=" + repr(parent_locks)
              + "\nMETADATA_SQL=" + repr(metadata_sql)
              + "\nMETADATA_LIFECYCLE=" + repr(metadata_lifecycle)
              + "\nMETADATA_SEARCH_PLAN=" + repr(metadata_search_plan)
              + "\nMETADATA_SEARCH_BATCH=" + repr(metadata_search_batch)
              + "\nNETWORK_FROM=" + repr(network_from)
              + "\nSOURCE_FROM_ATTEMPT=" + repr(source_from_attempt)
              + "\nARCHIVE_SHA=" + repr(archive_hash) + "\nGUARD=" + repr(host.resource_guard_source())
              + "\n" + WORKER)
    with host.connect() as client:
        preflight = ("import json,os,socket\n"
                     + "assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000\n"
                     + "n={'__name__':'asset_admission'}\n"
                     + f"exec({host.resource_guard_source()!r},n)\n"
                     + "s=n['read_snapshot']()\n"
                     + "print(json.dumps({'snapshot':s,'reasons':"
                     + "n['admission_reasons'](s,'stage',3*1024**3,3*1024**3)}))\n")
        admission = json.loads(host.execute(client, preflight, 30))
        admission.update(source_sha=sha, status="BLOCKED" if admission["reasons"] else "ADMITTED")
        (local.parent / ("application-test-host-admission.json" if application else "retention-test-host-admission.json")).write_text(
            json.dumps(admission, indent=2) + "\n", encoding="utf8")
        if admission["reasons"]:
            print(json.dumps(admission))
            raise SystemExit(2)
        host.execute(client, "import pathlib,os\np=pathlib.Path(" + repr(remote) + ")\n"
                     + "assert p.parent.resolve()==pathlib.Path(" + repr(host.PARENT) + ")\n"
                     + "assert p.parent.stat().st_uid==os.geteuid()\np.mkdir(mode=0o700)\n", 15)
        with client.open_sftp() as transfer:
            if previous:
                # Reuse only immutable source from the SAME exact SHA and a
                # completed admission rejection that created no containers.
                # The usual runtime lease and resource checks still run below.
                reuse = ("import pathlib,os,json,hashlib\n"
                         + "old=pathlib.Path(" + repr(previous) + ")\n"
                         + "new=pathlib.Path(" + repr(remote) + ")\n"
                         + "assert old.resolve()==old and old.stat().st_uid==os.geteuid()\n"
                         + "r=json.loads((old/'result.json').read_text())\n"
                         + "assert r['source_sha']==" + repr(sha) + "\n"
                         + "assert r['status']=='FAIL' and r.get('finished_utc') and not r['created_containers']\n"
                         + "assert r.get('reason','').startswith('BLOCKED: test-host resource admission:')\n"
                         + "p=old/'source.tar'\n"
                         + "assert p.resolve()==p and not p.is_symlink() and p.is_file()\n"
                         + "assert p.stat().st_uid==os.geteuid()\n"
                         + "assert hashlib.sha256(p.read_bytes()).hexdigest()==" + repr(archive_hash) + "\n"
                         + "assert new.resolve()==new and new.stat().st_uid==os.geteuid()\n"
                         + "os.link(p,new/'source.tar',follow_symlinks=False)\n"
                         + "print(json.dumps({'source_archive_sha256':" + repr(archive_hash)
                         + ",'source_attempt':" + repr(source_from_attempt) + "}))\n")
                compile(reuse, "asset_source_reuse", "exec")
                receipt = host.execute(client, reuse, 30)
                (local / ("source-reuse-" + sha + "-attempt-" + attempt + ".json")).write_text(
                    receipt, encoding="utf8")
            else:
                transfer.put(str(archive), remote + "/source.tar")
            with transfer.open(remote + "/worker.py", "wx") as stream:
                stream.write(worker)
        # The background worker holds the host lease and repeats admission.
        launch = ("import subprocess,pathlib\np=pathlib.Path(" + repr(remote) + ")\n"
                  + "with (p/'launcher.log').open('xb') as log:\n"
                  + " child=subprocess.Popen(['python3',str(p/'worker.py')],stdout=log,stderr=log,"
                  + "start_new_session=True)\nprint(child.pid)\n")
        print(json.dumps({"source_sha": sha, "remote": remote,
                          "launcher_pid": host.execute(client, launch, 15).strip()}))


def status(sha, attempt, application=False):
    remote = target(sha, attempt, application)
    code = ("import pathlib,json\np=pathlib.Path(" + repr(remote) + ")\n"
            + "r=p/'result.json'\nprint(r.read_text() if r.exists() else "
            + "json.dumps({'status':'STARTING','launcher_log_present':(p/'launcher.log').exists()}))\n")
    with host.connect() as client:
        result = json.loads(host.execute(client, code, 15))
        # Older staged builders could persist a successful test phase before
        # the native application build/cleanup had completed. Never expose
        # that intermediate phase as a completed acceptance result.
        if not result.get("finished_utc") and result.get("status") in {"PASS", "FAIL"}:
            result["status"] = "RUNNING"
        if application:
            receipt = ROOT / "docs/development/knowledge-asset-protection/evidence/application-test-host.json"
            receipt.write_text(json.dumps(result, indent=2) + "\n", encoding="utf8")
        if result.get("status") in {"PASS", "FAIL", "PARTIAL"}:
            local = ROOT / "docs/development/knowledge-asset-protection/evidence/local"
            with client.open_sftp() as transfer:
                try:
                    transfer.get(remote + "/tests.jsonl", str(local / ("retention-" + sha + ".jsonl")))
                except FileNotFoundError:
                    result["test_log_available"] = False
            destination = local.parent / ("application-test-host.json" if application else "retention-test-host.json")
            destination.write_text(json.dumps(result, indent=2) + "\n", encoding="utf8")
            (local / ("retention-" + sha + "-attempt-" + attempt + ".json")).write_text(
                json.dumps(result, indent=2) + "\n", encoding="utf8")
    print(json.dumps(result))
    if result.get("status") in {"FAIL", "PARTIAL"}:
        raise SystemExit(1)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["start", "status"])
    parser.add_argument("sha")
    parser.add_argument("--attempt", default="1")
    parser.add_argument("--application", action="store_true")
    parser.add_argument("--cache-from", default="")
    parser.add_argument("--build-app", action="store_true")
    parser.add_argument("--network-from", default="")
    parser.add_argument("--source-from-attempt", default="")
    parser.add_argument("--parent-locks", action="store_true")
    parser.add_argument("--metadata-sql", action="store_true")
    parser.add_argument("--metadata-lifecycle", action="store_true")
    parser.add_argument("--metadata-search-plan", action="store_true")
    parser.add_argument("--metadata-search-batch", choices=["all", "upper-and-density"], default="all")
    args = parser.parse_args()
    if args.action == "start":
        start(args.sha, args.attempt, args.application, args.cache_from, args.build_app, args.network_from,
              args.source_from_attempt, args.parent_locks, args.metadata_sql, args.metadata_lifecycle,
              args.metadata_search_plan, args.metadata_search_batch)
    else:
        status(args.sha, args.attempt, args.application)
