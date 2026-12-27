"""Predeclared finite contracts, selected before DB fixtures by version preflight."""
import json
from pathlib import Path

CASES=[
 {'name':'root_clean_restricted','user':'root','env':'clean_restricted','cwd':None},
 {'name':'container_default_clean','user':None,'env':'clean_restricted','cwd':None},
 {'name':'postgres_clean_restricted','user':'postgres','env':'clean_restricted','cwd':None},
 {'name':'root_inherited_env','user':'root','env':'inherited','cwd':None},
 {'name':'root_clean_image_path','user':'root','env':'clean_image_path','cwd':None},
 {'name':'root_clean_tmp_cwd','user':'root','env':'clean_restricted','cwd':'/tmp'},
 {'name':'missing_cwd_control','user':'root','env':'clean_restricted','cwd':'/synthetic-missing-cwd'},
 {'name':'missing_psql_control','user':'root','env':'missing_path','cwd':None},
 {'name':'positive_protocol_control','user':'postgres','env':'inherited','cwd':None},
]
START_REASONS=['NONEMPTY_STDERR','PSQL_EOF_OR_FAILURE','PSQL_EXITED','CLIENT_PIPE_CLOSED']
PROFILES={
 'restricted_present_warning_absent':(True,False),
 'restricted_absent_warning_absent':(False,False),
 'restricted_present_warning_present':(True,True),
 'restricted_absent_warning_present':(False,True),
}
def key(auth,adapter,case):
    return auth+'/'+adapter+'/'+case

def build_contracts(profile):
    if profile not in PROFILES:
        raise ValueError('UNKNOWN_PREFLIGHT_PROFILE')
    restricted_available,warning_present=PROFILES[profile]
    rows=[]
    for auth in ('trust','peer','scram-sha-256'):
        for adapter in ('legacy','diagnostic'):
            specs=CASES+[{'name':'raw_empty_aggregate','user':'postgres','env':'inherited','cwd':None}]
            if auth=='trust':
                specs += [{'name':n,'user':'postgres','env':'inherited','cwd':None,'stdin_file':True}
                          for n in ('stdin_error_format','mixed_message_format')]
            for spec in specs:
                case=spec['name']
                cause=('MISSING_CWD' if case=='missing_cwd_control' else
                       'MISSING_PROGRAM' if spec['env']=='missing_path' or
                         (not restricted_available and spec['env']=='clean_restricted') else
                       'PREFLIGHT_WARNING' if warning_present and spec['env'] in ('clean_restricted','clean_image_path') else
                       'PASSWORD_REQUIRED' if auth=='scram-sha-256' else
                       'PEER_MISMATCH' if auth=='peer' and spec['user']=='root' else 'NONE')
                c={'key':key(auth,adapter,case),'auth':auth,'adapter':adapter,'case':case,
                   'execution_state':'EXECUTED','skipped':False,'framework_error':False,
                   'diagnostics_present':adapter=='diagnostic','spec':spec,'cause':cause}
                if cause!='NONE':
                    codes={'MISSING_CWD':['UNKNOWN',126,127,255], 'MISSING_PROGRAM':['UNKNOWN',127],
                           'PREFLIGHT_WARNING':['UNKNOWN',2],
                           'PASSWORD_REQUIRED':['UNKNOWN',2], 'PEER_MISMATCH':['UNKNOWN',2]}[cause]
                    cats={'MISSING_CWD':['WRAPPER_ERROR_FORMAT','STDERR_UNCLASSIFIED'],
                          'PREFLIGHT_WARNING':['WARNING_OR_NOTICE_FORMAT','CLIENT_ERROR_FORMAT'],
                          'MISSING_PROGRAM':['WRAPPER_ERROR_FORMAT'],
                          'PASSWORD_REQUIRED':['CLIENT_ERROR_FORMAT','WARNING_OR_NOTICE_FORMAT'],
                          'PEER_MISMATCH':['CLIENT_ERROR_FORMAT']}[cause]
                    c.update(status='stopped',reasons=START_REASONS,first_begin_echo_confirmed=False,
                             phase='SCHEMA_BEGIN',echo_confirmed_count=0,last_echo_confirmed_phase='UNKNOWN',
                             schema_validated=False,schema_commit=False,finish=False,
                             exit_codes=codes,stderr_categories=cats)
                elif case=='raw_empty_aggregate':
                    c.update(status='stopped',reasons=['EMPTY_AGGREGATE_NOT_JSON'],first_begin_echo_confirmed=True,
                             phase='SCHEMA_SELECT',echo_confirmed_count=4,last_echo_confirmed_phase='SCHEMA_SELECT',
                             schema_validated=False,schema_commit=False,finish=False,
                             exit_codes=['UNKNOWN'],stderr_categories=[])
                elif case in ('stdin_error_format','mixed_message_format'):
                    cats=['ERROR_FORMAT'] if case=='stdin_error_format' else ['ERROR_FORMAT','WARNING_OR_NOTICE_FORMAT']
                    c.update(status='stopped',reasons=['NONEMPTY_STDERR'],first_begin_echo_confirmed=True,
                             phase='SCHEMA_SELECT',echo_confirmed_count=3,last_echo_confirmed_phase='SCHEMA_SET_LOCK_TIMEOUT',
                             schema_validated=False,schema_commit=False,finish=False,
                             exit_codes=['UNKNOWN',3],stderr_categories=cats)
                else:
                    c.update(status='observed',reasons=['NONE'],first_begin_echo_confirmed=True,
                             phase='COMPLETE',echo_confirmed_count=5,last_echo_confirmed_phase='SCHEMA_COMMIT',
                             schema_validated=True,schema_commit=True,finish=True,
                             exit_codes=[0],stderr_categories=[])
                rows.append(c)
    assert len(rows)==64 and len({r['key'] for r in rows})==64
    return rows

class ContractFailure(Exception):
    pass

class Registry:
    def __init__(self,profile,path=None):
        content=json.loads((Path(path) if path else Path(__file__).with_name('EXPECTATIONS.json')).read_text(encoding='ascii'))
        expected=build_contracts(profile)
        if set(content)!=set(PROFILES) or any(content.get(p)!=build_contracts(p) for p in PROFILES):
            raise ContractFailure('FIXED_CONTRACTS_CHANGED')
        self.expected={r['key']:r for r in expected}
        self.seen={}
    def accept(self,k,actual):
        if k not in self.expected or k in self.seen:
            raise ContractFailure('UNEXPECTED_OR_DUPLICATE_CASE')
        c=self.expected[k]
        exact=('execution_state','skipped','framework_error','status','first_begin_echo_confirmed',
               'phase','echo_confirmed_count','last_echo_confirmed_phase')
        for field in exact:
            if field not in actual or type(actual[field]) is not type(c[field]) or actual[field]!=c[field]:
                raise ContractFailure('CASE_FIELD_MISMATCH')
        if actual.get('reason') not in c['reasons']:
            raise ContractFailure('CASE_REASON_MISMATCH')
        rc=actual.get('client_exit_code_before_cleanup')
        if not ((type(rc) is int or rc=='UNKNOWN') and rc in c['exit_codes']):
            raise ContractFailure('CASE_EXIT_CODE_MISMATCH')
        d=actual.get('diagnostics')
        if (isinstance(d,dict)) is not c['diagnostics_present']:
            raise ContractFailure('DIAGNOSTIC_PRESENCE_MISMATCH')
        if d is not None:
            for name in ('phase','last_echo_confirmed_phase','echo_confirmed_count'):
                if type(d.get(name)) is not type(c[name]) or d.get(name)!=c[name]:
                    raise ContractFailure('DIAGNOSTIC_BOUNDARY_MISMATCH')
            for name,wanted in (('schema_result_validated',c['schema_validated']),
                                ('schema_commit_echo_confirmed',c['schema_commit']),('finish_confirmed',c['finish'])):
                if type(d.get(name)) is not bool or d[name] is not wanted:
                    raise ContractFailure('DIAGNOSTIC_CONFIRMATION_MISMATCH')
            if d.get('client_exit_code_before_cleanup')!=rc or d.get('client_started') is not True:
                raise ContractFailure('DIAGNOSTIC_CLIENT_MISMATCH')
            is_stderr=actual['reason']=='NONEMPTY_STDERR'
            if d.get('stderr_seen') is not is_stderr:
                raise ContractFailure('DIAGNOSTIC_STDERR_MISMATCH')
            allowed=c['stderr_categories'] if is_stderr else ['UNKNOWN']
            if d.get('stderr_category') not in allowed or d.get('reported_sqlstate')!='UNKNOWN':
                raise ContractFailure('DIAGNOSTIC_ERROR_FORMAT_MISMATCH')
        self.seen[k]=actual
    def finish(self):
        if set(self.seen)!=set(self.expected) or len(self.seen)!=64:
            raise ContractFailure('MISSING_CASES')
        return True
