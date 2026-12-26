"""Public, synthetic validation. Raw subprocess output never leaves temp storage."""
from pathlib import Path
import contextlib,hashlib,json,os,re,subprocess,sys,tempfile

HERE=Path(__file__).resolve().parent
ROOT=HERE.parents[2]
BASE='77a1a7db81bda9c289c26a091036623737f5a778'
BRANCH='ci/wiki-settlement-validation-20261227-03'
ZERO='0'*40
DBPASSWORD='synthetic-settlement-ci-only'
EXCLUDED='TestFailedWikiSettlementPostgresClaimsAndIdentity/bad_json'

class Failure(Exception):pass
def need(value,code):
    if not value:raise Failure(code)

def entry_gate(env,event):
    need(env.get('GITHUB_REPOSITORY_ID')=='1341379570','REPOSITORY_ID')
    need(env.get('GITHUB_REPOSITORY')=='suoak/WeKnora','REPOSITORY_NAME')
    need(env.get('GITHUB_EVENT_NAME')=='push','EVENT_TYPE')
    need(env.get('GITHUB_REF')=='refs/heads/'+BRANCH,'BRANCH')
    need(env.get('GITHUB_RUN_ATTEMPT')=='1','ATTEMPT')
    need(env.get('GITHUB_WORKFLOW_REF')=='suoak/WeKnora/.github/workflows/wiki-settlement-validation.yml@refs/heads/'+BRANCH,'WORKFLOW_REF')
    need(env.get('GITHUB_WORKFLOW_SHA')==env.get('GITHUB_SHA'),'WORKFLOW_SOURCE')
    need(event.get('created') is True and event.get('deleted') is False and event.get('forced') is False,'FIRST_CREATE_ONLY')
    need(event.get('before')==ZERO,'EMPTY_PREVIOUS_REF')
    head=event.get('head_commit')
    need(isinstance(head,dict) and event.get('after')==env.get('GITHUB_SHA') and head.get('id')==env.get('GITHUB_SHA'),'EVENT_HEAD')
    need(isinstance(head.get('tree_id'),str) and bool(re.fullmatch('[0-9a-f]{40}',head['tree_id'])),'EVENT_TREE_FORMAT')
    need(bool(re.fullmatch('[0-9a-f]{40}',env.get('GITHUB_SHA',''))),'HEAD_FORMAT')

def child_env():
    allowed=('PATH','HOME','TMPDIR','LANG','LC_ALL','GOROOT','GOPATH','GOCACHE','GOMODCACHE')
    env={k:os.environ[k] for k in allowed if k in os.environ}
    env.update(GOTOOLCHAIN='local',GOFLAGS='-mod=readonly',CGO_ENABLED='1',GOMAXPROCS='4',PGPASSWORD=DBPASSWORD)
    dsn='postgres://postgres:'+DBPASSWORD+'@127.0.0.1:5432/'
    env.update(WIKI_FAILED_SETTLEMENT_ISOLATED_CI='1',WIKI_SETTLEMENT_POSTGRES_DSN=dsn+'wiki_settlement_ci?sslmode=disable',SYNC_EXECUTION_POSTGRES_DSN=dsn+'wiki_settlement_ci?sslmode=disable',REQUIRE_SYNC_EXECUTION_POSTGRES='1',FEISHU_LEGACY_TEST_DSN=dsn+'feishu_atomic_test?sslmode=disable',WIKI_SELECTION_NATIVE_TEST='true',REDIS_ADDR='127.0.0.1:6379',REQUIRE_WIKI_ABORT_PROGRESS_POSTGRES='1',FEISHU_RECOVERY_REAL_REDIS_ADDR='127.0.0.1:6379')
    return env

class Runner:
    def __init__(self,scratch):self.scratch=scratch;self.index=0
    def run(self,args,cwd=ROOT,timeout=1200):
        self.index+=1;out=self.scratch/('o'+str(self.index));err=self.scratch/('e'+str(self.index))
        try:
            with out.open('wb') as stdout,err.open('wb') as stderr:
                proc=subprocess.run(args,cwd=cwd,env=child_env(),stdout=stdout,stderr=stderr,timeout=timeout)
        except subprocess.TimeoutExpired:raise Failure('SUBPROCESS_TIMEOUT')
        need(out.stat().st_size<=64*1024*1024 and err.stat().st_size<=64*1024*1024,'OUTPUT_LIMIT')
        return proc.returncode,out.read_text(encoding='utf-8',errors='replace')
    def ok(self,args,cwd=ROOT,timeout=1200):
        code,text=self.run(args,cwd,timeout);need(code==0,'SUBPROCESS_FAILED');return text

def events(text):
    try:
        data=[json.loads(line) for line in text.splitlines() if line.strip()]
        need(all(isinstance(e,dict) and all(isinstance(e[k],str) for k in ('Test','Action','Output') if k in e) for e in data),'INVALID_TEST_EVENTS')
        return data
    except (ValueError,TypeError):raise Failure('INVALID_TEST_EVENTS')

def test_observations(data,plan,code):
    # Only names from the sealed plan can reach the public summary. Never copy
    # Output, timestamps, paths, SQL, error strings, or unplanned test names.
    names=set(plan['roots']+plan['required_subtests'])
    actions={n:'not_observed' for n in names}
    severity={'not_observed':0,'run':1,'pass':2,'skip':3,'fail':4}
    categories=set()
    guard_stages={}
    markers={
        'SQLSTATE 23505':'PG_UNIQUE_VIOLATION',
        'SQLSTATE 22P02':'PG_INVALID_TEXT',
        'SQLSTATE 25P02':'PG_TRANSACTION_ABORTED',
        'SQLSTATE 40P01':'PG_DEADLOCK',
        'SQLSTATE 40001':'PG_SERIALIZATION',
        'WARNING: DATA RACE':'RACE_DETECTED',
        'context deadline exceeded':'CONTEXT_DEADLINE',
        'test timed out':'TEST_TIMEOUT',
        'guard must not borrow an additional connection':'GUARD_POOL_WAIT',
        'guard not reached':'GUARD_NOT_REACHED',
        'lock not reached':'LOCK_NOT_REACHED',
        'an independent inner transaction must be rejected':'GUARD_INNER_TRANSACTION',
        'existing inner transaction connection was overwritten':'GUARD_POOL_OVERWRITTEN',
    }
    for e in data:
        name,action=e.get('Test'),e.get('Action')
        if name in names and action in severity and severity[action]>severity[actions[name]]:actions[name]=action
        output=e.get('Output','')
        categories.update(category for marker,category in markers.items() if marker in output)
        if name in names:
            for stage,stage_code in re.findall(r'\bwiki_guard_stage=([a-z_]+) code=([A-Z_]+)\b',output):
                if stage in ('startup','selection','source_before_revoke','source_authority','settlement') and stage_code in ('OK','SOURCE_UNVERIFIED','SOURCE_CHANGED','SOURCE_RESTRICTED','CHECKPOINT_UNAVAILABLE','DEADLINE','OTHER_FAILURE'):
                    guard_stages.setdefault(name,{}).setdefault(stage,stage_code)
    if any(e.get('Action')=='fail' and 'Test' in e for e in data):categories.add('TEST_ASSERTION_OR_RUNTIME_FAILURE')
    if code not in (None,0) and not any(e.get('Action')=='fail' and 'Test' in e for e in data):categories.add('GO_PACKAGE_FAILURE')
    return {'root_count':len(plan['roots']),'roots':{n:actions[n] for n in plan['roots']},
            'required_subtests':{n:actions[n] for n in plan['required_subtests']},
            'executed_skip_count':sum(e.get('Action')=='skip' for e in data),
            'go_exit_code':code,'error_categories':sorted(categories),'guard_stages':guard_stages}

def verify_tests(data,plan):
    need(bool(plan['roots']) and len(plan['roots'])==len(set(plan['roots'])),'EMPTY_TEST_PLAN')
    final={e['Test']:e['Action'] for e in data if 'Test' in e and e.get('Action') in ('pass','fail','skip')}
    need(not any(e.get('Action')=='skip' for e in data),'TEST_SKIPPED')
    need(not any(e.get('Action')=='fail' for e in data),'TEST_FAILED')
    need(all(final.get(n)=='pass' for n in plan['roots']+plan['required_subtests']),'TEST_MISSING')
    excluded=plan.get('excluded_unrepresentable_subtests',[])
    need(all(n not in final for n in excluded),'EXCLUDED_CASE_EXECUTED')
    return {'root_count':len(plan['roots']),'roots':{n:'pass' for n in plan['roots']},'required_subtests':{n:'pass' for n in plan['required_subtests']},'executed_skip_count':0,'unrepresentable_subtests_excluded':excluded}

def suite(run,name,cwd=ROOT,report=None):
    plan=json.loads((HERE/'plan.json').read_bytes())[name]
    if report is None:report={}
    report.update(test_observations([],plan,None))
    try:
        regex='^('+'|'.join(re.escape(n) for n in plan['roots'])+')$'
        listed=run.ok(['go','test','-race','-list',regex,plan['package']],cwd)
        need({n.strip() for n in listed.splitlines() if n.startswith('Test')}==set(plan['roots']),'TEST_LIST_MISMATCH')
        args=['go','test','-race','-json','-count=1','-timeout=15m',plan['package'],'-run',regex]
        excluded=plan.get('excluded_unrepresentable_subtests',[])
        need(excluded in ([],[EXCLUDED]),'EXCLUSION_DRIFT')
        if excluded:args+=['-skip','^'+re.escape(EXCLUDED)+'$']
        code,text=run.run(args,cwd,1800)
        report['go_exit_code']=code
        data=events(text);report.update(test_observations(data,plan,code))
        result=verify_tests(data,plan);need(code==0,'GO_TEST_EXIT')
        report.update(result);return report
    except Failure as error:
        report['failure_code']=str(error);raise

def baseline(run,label):
    path=run.scratch/label
    run.ok(['git','worktree','add','--detach','--no-checkout',str(path),BASE])
    run.ok(['git','sparse-checkout','set','--cone','internal','cmd','config','migrations','scripts','third_party','docreader','docs'],path)
    run.ok(['git','-c','core.autocrlf=false','checkout','--detach',BASE],path)
    return path

def check_red(text,code,roots,messages):
    data=events(text);failed={e.get('Test') for e in data if e.get('Action')=='fail'}
    output=''.join(e.get('Output','') for e in data)
    need(code!=0 and set(roots)<=failed and all(s in output for s in messages),'BASELINE_ASSERTION_NOT_REPRODUCED')
    return {'expected_failed_roots':roots,'exact_assertions_observed':True,'race_warning_observed':'WARNING: DATA RACE' in output}

def red_cases(run):
    count=baseline(run,'variant-count')
    (count/'internal/application/service/wiki_failed_native_service_test.go').write_bytes((HERE/'baseline-native-service.go.txt').read_bytes())
    code,text=run.run(['go','test','-race','-json','-count=1','-timeout=5m','./internal/application/service','-run','^TestFailedWikiNativeServiceAbortRestart/sqlite$'],count)
    result={'retry_budget':check_red(text,code,['TestFailedWikiNativeServiceAbortRestart/sqlite'],['failed settlement consumed retry budget before commit'])}
    pool=baseline(run,'variant-pool')
    run.ok(['git','-c','core.autocrlf=false','apply',str(HERE/'prior-candidate.patch')],pool)
    (pool/'internal/application/repository/wiki_failed_sourceguard_pool_test.go').write_bytes((HERE/'prior-pool-counterexample.go.txt').read_bytes())
    result['pool_wait']=suite(run,'prior_pool',pool)
    nested=baseline(run,'variant-transaction')
    run.ok(['git','-c','core.autocrlf=false','apply',str(HERE/'transaction-regression.patch')],nested)
    (nested/'internal/application/repository/wiki_source_guard_p1_test.go').write_bytes((HERE/'p1-red.go.txt').read_bytes())
    code,text=run.run(['go','test','-race','-json','-count=1','-timeout=45s','./internal/application/repository','-run','^TestFailedWikiSourceGuardP1(NestedTransactions|LazyConstructorsConcurrent)$'],nested)
    result['transaction_and_registration']=check_red(text,code,['TestFailedWikiSourceGuardP1NestedTransactions','TestFailedWikiSourceGuardP1LazyConstructorsConcurrent'],['an independent inner transaction must be rejected','lazy constructors registered callbacks on an active shared DB'])
    return result

def checkout_identity(run,event):
    need(run.ok(['git','rev-parse','HEAD']).strip()==os.environ['GITHUB_SHA'],'CHECKOUT_HEAD')
    need(run.ok(['git','show','-s','--format=%P','HEAD']).strip()==BASE,'PUBLIC_PARENT')
    need(run.ok(['git','rev-parse','HEAD^{tree}']).strip()==event['head_commit']['tree_id'],'PUBLIC_TREE')
    need(not run.ok(['git','status','--porcelain']).strip(),'DIRTY_TREE')

def preflight(run,event):
    checkout_identity(run,event)
    version=run.ok(['go','version']).strip();need(version=='go version go1.26.8 linux/amd64','GO_VERSION')
    run.ok(['psql','--version']);run.ok(['redis-cli','--version'])
    pg=['psql','-X','-h','127.0.0.1','-p','5432','-U','postgres','-d','wiki_settlement_ci','-v','ON_ERROR_STOP=1','-At','-c']
    need(run.ok(pg+["SELECT current_database(), current_user, current_setting('server_version_num')::int / 10000"]).strip()=='wiki_settlement_ci|postgres|17','PG_IDENTITY')
    need(run.ok(['redis-cli','-h','127.0.0.1','-p','6379','PING']).strip()=='PONG','REDIS_IDENTITY')
    run.ok(pg+['CREATE DATABASE feishu_atomic_test'])
    run.ok(pg+["DO $$ BEGIN PERFORM 'invalid-json'::jsonb; RAISE EXCEPTION 'JSONB rejection missing'; EXCEPTION WHEN invalid_text_representation THEN NULL; END $$"])
    for path,blob in json.loads((HERE/'application-blobs.json').read_bytes()).items():
        need(run.ok(['git','hash-object',path]).strip()==blob,'APPLICATION_BLOB_DRIFT')
    for path,digest in json.loads((HERE/'inputs.json').read_bytes()).items():
        need(hashlib.sha256((HERE/path).read_bytes()).hexdigest()==digest,'REGRESSION_INPUT_DRIFT')
    return {'go':'1.26.8','postgres_major':17,'redis_loopback_verified':True,'databases':['wiki_settlement_ci','feishu_atomic_test'],'jsonb_invalid_rejected':True}

def main():
    output=Path(os.environ['RUNNER_TEMP'])/'wiki-validation-public';output.mkdir(exist_ok=True)
    summary={'schema':1,'public_commit':os.environ.get('GITHUB_SHA',''),'event':'push','attempt':1,'status':'failed','expected_root_count':70,'stage':'entry'}
    status=1
    try:
        with tempfile.TemporaryDirectory(prefix='wiki-validation-',dir=os.environ['RUNNER_TEMP']) as tmp:
            run=Runner(Path(tmp));event=json.loads(Path(os.environ['GITHUB_EVENT_PATH']).read_bytes())
            entry_gate(os.environ,event)
            summary['stage']='preflight';summary['preflight']=preflight(run,event)
            summary['stage']='historical_regressions'
            summary['historical_regressions']=red_cases(run)
            summary['suites']={}
            for name in ['repository','service','startup','deletion']:
                summary['stage']=name;summary['suites'][name]={}
                suite(run,name,report=summary['suites'][name])
            need(sum(v['root_count'] for v in summary['suites'].values())==70,'ROOT_TOTAL')
            summary['stage']='vet'
            run.ok(['go','vet','./internal/application/repository','./internal/application/service','./internal/container','./cmd/knowledge-delete-recover'])
            need(not run.ok(['git','status','--porcelain']).strip(),'SOURCE_TREE_CHANGED')
            summary.update(required_root_count=70,vet_package_count=4)
        summary['status']='passed';summary['stage']='complete';status=0
    except Failure as error:summary['failure_code']=str(error)
    except BaseException:summary['failure_code']='UNEXPECTED_VALIDATION_ERROR'
    (output/'summary.json').write_text(json.dumps(summary,indent=2)+'\n',encoding='utf-8')
    print(json.dumps({'status':summary['status'],'required_root_count':summary.get('required_root_count',0),'failure_code':summary.get('failure_code')}))
    return status

if __name__=='__main__':sys.exit(main())
