"""Parser/argv/ownership unit checks, never Docker or PostgreSQL."""
import contextlib
import copy
import hashlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import tarfile
import types
import unittest
from unittest.mock import patch
import verify_bundle
import contracts
import preflight_image
import cleanup_owned
import probe
import client_diagnostic as client

def unit_audit(event,args):
    if event in ('subprocess.Popen','socket.connect','socket.bind','socket.getaddrinfo','os.system'):
        raise AssertionError('UNIT_TEST_REAL_IO_FORBIDDEN')
sys.addaudithook(unit_audit)

CID='a'*64
PROFILE='restricted_present_warning_absent'

def sample(c):
    reason=c['reasons'][0]
    rc=c['exit_codes'][0]
    d=None
    if c['diagnostics_present']:
        d={'phase':c['phase'],'last_echo_confirmed_phase':c['last_echo_confirmed_phase'],
           'echo_confirmed_count':c['echo_confirmed_count'],'client_started':True,
           'client_exit_code_before_cleanup':rc,'stderr_seen':reason=='NONEMPTY_STDERR',
           'stderr_category':c['stderr_categories'][0] if reason=='NONEMPTY_STDERR' else 'UNKNOWN',
           'reported_sqlstate':'UNKNOWN','startup_error_class':'UNKNOWN',
           'schema_result_validated':c['schema_validated'],'schema_commit_echo_confirmed':c['schema_commit'],
           'finish_confirmed':c['finish']}
    return {'execution_state':'EXECUTED','skipped':False,'framework_error':False,
            'status':c['status'],'reason':reason,'first_begin_echo_confirmed':c['first_begin_echo_confirmed'],
            'phase':c['phase'],'echo_confirmed_count':c['echo_confirmed_count'],
            'last_echo_confirmed_phase':c['last_echo_confirmed_phase'],
            'client_exit_code_before_cleanup':rc,'diagnostics':d,
            'stdin_prefix_seen':False,'mixed_same_chunk_seen':False}

def mock_controller(fault=None):
    expected={c['key']:c for c in contracts.build_contracts(PROFILE)}
    active={}
    def cluster(auth):
        active['auth']=auth
        probe.OWNED.add(CID)
        return CID,{'synthetic_policy':True},{'postgres':'17.9','psql':'17.9'}
    def result(cid,module,spec,sql=probe.FRAMED):
        label='legacy' if module is probe.client_legacy else 'diagnostic'
        c=expected[contracts.key(active['auth'],label,spec['name'])]
        value=sample(c)
        if fault:
            fault(c,value)
        return value
    output=io.StringIO()
    failure=None
    with tempfile.TemporaryDirectory() as directory:
        parent=Path(directory)
        pref={'passed':True,'image':probe.IMAGE['image'],'saved_config_digest':probe.IMAGE['config_digest'],
              'path':probe.IMAGE['path'],'profile':PROFILE,'psql_version':'17.9','postgres_version':'17.9',
              'image_id_semantics':'config_digest','runtime_image_id':probe.IMAGE['config_digest'],
              'no_database_started':True,'sleep_absolute_confirmed':True,'tools_executable_confirmed':True,
              'restricted_available':True,'warning_present':False}
        (parent/'preflight.json').write_text(json.dumps(pref),encoding='ascii')
        clean={'PATH':'/usr/bin:/bin','HOME':str(parent/'home'),'DOCKER_CONFIG':str(parent/'docker'),
               'PROBE_LEDGER':str(parent/'owned-containers.txt'),'PROBE_PREFLIGHT':str(parent/'preflight.json')}
        with patch.object(sys,'platform','linux'),patch.object(os,'geteuid',return_value=1000,create=True), \
             patch.dict(os.environ,clean,clear=True),patch.object(sys,'addaudithook'), \
             patch.object(probe,'create_cluster',side_effect=cluster),patch.object(probe,'probe',side_effect=result), \
             patch.object(probe,'command',return_value=b'') as command,contextlib.redirect_stdout(output):
            try:
                probe.main()
            except Exception as error:
                failure=error
    payload=json.loads(next(line.split('=',1)[1] for line in output.getvalue().splitlines() if line.startswith('SYNTHETIC_PG_EVIDENCE=')))
    return failure,payload,command.call_count

class ProbeTests(unittest.TestCase):
    def setUp(self):
        probe.OWNED.add(CID)
    def tearDown(self):
        probe.OWNED.discard(CID)
    def test_start_only_owned_container(self):
        probe.validate_docker(['docker','start',CID])
        with self.assertRaises(probe.ProbeFailure):
            probe.validate_docker(['docker','start','b'*64])
    def test_no_access_existing_container(self):
        with self.assertRaises(probe.ProbeFailure):
            probe.validate_docker(['docker','exec','existing-db','psql'])
    def test_no_host_shell_or_network_tool(self):
        for argv in (['sh','-c','id'],['curl','example.invalid'],['docker','ps']):
            with self.assertRaises(probe.ProbeFailure):
                probe.validate_docker(argv)
    def test_clean_path_and_no_password_env(self):
        spec={'user':'root','env':'clean_restricted','cwd':None}
        argv=probe.client_argv(CID,spec)
        probe.validate_docker(argv)
        self.assertIn('PATH=/usr/local/bin:/usr/bin:/bin',argv)
        self.assertIn('PGPASSFILE=/dev/null',argv)
        self.assertFalse(any(x.startswith('PGPASSWORD=') for x in argv))
        self.assertNotIn('-f',argv)
    def test_synthetic_stdin_prefix_control_is_explicit(self):
        argv=probe.client_argv(CID,{'user':'postgres','env':'inherited','cwd':'/tmp','stdin_file':True})
        probe.validate_docker(argv)
        self.assertEqual(argv[-2:],['-f','-'])
    def test_unknown_exec_option_rejected(self):
        with self.assertRaises(probe.ProbeFailure):
            probe.validate_docker(['docker','exec','--privileged',CID,'psql'])
    def test_stdin_prefix_safe_code(self):
        self.assertEqual(client.classify_client_stderr(b'psql:<stdin>:3: ERROR:  42501: synthetic'),('SQLSTATE_FORMAT_ALLOWED','42501'))
    def test_mixed_error_priority_both_orders(self):
        for raw in (b'WARNING: synthetic\nERROR: synthetic',b'ERROR: synthetic\nNOTICE: synthetic'):
            self.assertEqual(client.classify_client_stderr(raw),('ERROR_FORMAT','UNKNOWN'))
    def test_sensitive_prefix_not_published(self):
        out=client.classify_client_stderr(b'psql:/SYNTHETIC_PRIVATE_PATH:1: ERROR:  42501: SYNTHETIC_PRIVATE_VALUE')
        self.assertEqual(out[1],'UNKNOWN')
        self.assertNotIn('SYNTHETIC_PRIVATE',json.dumps(out))
    def test_password_auth_is_fixture_only_and_cases_finite(self):
        self.assertEqual(len(probe.CASES),9)
        self.assertEqual(probe.IMAGE['tag'],'17.9-bookworm')
        self.assertTrue(probe.IMAGE['image'].startswith('docker.io/library/postgres@sha256:'))
    def test_complete_controller_with_synthetic_results_and_cleanup(self):
        failure,payload,calls=mock_controller()
        self.assertIsNone(failure)
        self.assertEqual(len(payload['cases']),64)
        self.assertEqual(payload['remaining_owned_containers'],0)
        self.assertEqual(payload['suite_status'],'PASSED')
        self.assertIsNone(payload['framework_failure'])
        self.assertEqual(calls,6)
    def test_incomplete_container_isolation_is_rejected(self):
        with self.assertRaises(probe.ProbeFailure):
            probe.validate_docker(['docker','create',probe.IMAGE['image']])
    def test_staging_rejects_extra_file(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory)
            (root/'extra').write_text('synthetic',encoding='ascii')
            with self.assertRaises(ValueError):
                verify_bundle.stage(root,root/'target')
    def test_staging_rejects_link_before_read(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory)
            with patch.object(Path,'is_symlink',return_value=True),self.assertRaises(ValueError):
                verify_bundle.stage(root,root/'target')

class ContractTests(unittest.TestCase):
    def test_edited_predeclaration_file_fails(self):
        content={p:contracts.build_contracts(p) for p in contracts.PROFILES}
        content[PROFILE].pop()
        with tempfile.TemporaryDirectory() as directory:
            p=Path(directory)/'contracts.json'
            p.write_text(json.dumps(content),encoding='ascii')
            with self.assertRaises(contracts.ContractFailure):
                contracts.Registry(PROFILE,p)
    def test_all_four_predeclared_profiles_have_exact_64_valid_rows(self):
        for profile in contracts.PROFILES:
            registry=contracts.Registry(profile)
            for k,c in registry.expected.items():
                registry.accept(k,sample(c))
            self.assertTrue(registry.finish())
    def test_missing_case_fails(self):
        registry=contracts.Registry(PROFILE)
        for k,c in list(registry.expected.items())[:-1]:
            registry.accept(k,sample(c))
        with self.assertRaises(contracts.ContractFailure):
            registry.finish()
    def test_duplicate_fails(self):
        registry=contracts.Registry(PROFILE)
        k,c=next(iter(registry.expected.items()))
        registry.accept(k,sample(c))
        with self.assertRaises(contracts.ContractFailure):
            registry.accept(k,sample(c))
    def test_unexpected_case_fails(self):
        with self.assertRaises(contracts.ContractFailure):
            contracts.Registry(PROFILE).accept('unknown',{})
    def test_missing_skipped_wrong_phase_reason_and_boolean_type_fail(self):
        changes=[('status','unexpected'),('reason','CLIENT_EXCEPTION_UNCLASSIFIED'),
                 ('reason','DEADLINE_EXCEEDED'),('skipped',True),('framework_error',True),
                 ('execution_state','SKIPPED'),('phase','UNKNOWN'),('echo_confirmed_count',True),
                 ('first_begin_echo_confirmed',1)]
        for field,value in changes:
            with self.subTest(field=field,value=value):
                registry=contracts.Registry(PROFILE)
                k,c=next(iter(registry.expected.items()))
                actual=sample(c);actual[field]=value
                with self.assertRaises(contracts.ContractFailure):
                    registry.accept(k,actual)
        registry=contracts.Registry(PROFILE)
        k,c=next(iter(registry.expected.items()))
        actual=sample(c);actual.pop('phase')
        with self.assertRaises(contracts.ContractFailure):
            registry.accept(k,actual)
    def test_diagnostic_boundaries_cannot_disagree_with_wire(self):
        registry=contracts.Registry(PROFILE)
        k,c=next((k,c) for k,c in registry.expected.items() if c['adapter']=='diagnostic')
        actual=sample(c)
        actual['diagnostics']['echo_confirmed_count']+=1
        with self.assertRaises(contracts.ContractFailure):
            registry.accept(k,actual)
    def test_negative_control_framework_failure_is_not_expected_stop(self):
        def fault(c,value):
            if c['case']=='missing_psql_control':
                raise probe.ProbeFailure('SYNTHETIC_PRIVATE_ERROR_VALUE')
        failure,payload,_=mock_controller(fault)
        self.assertIsInstance(failure,probe.ProbeFailure)
        self.assertEqual(payload['suite_status'],'FAILED')
        self.assertEqual(payload['framework_failure'],'HARNESS_FAILED')
        self.assertLess(len(payload['cases']),64)
        self.assertNotIn('SYNTHETIC_PRIVATE_ERROR_VALUE',json.dumps(payload))
    def test_negative_control_wrong_reason_skipped_and_missing_phase_fail_suite(self):
        for action in ('reason','skip','missing'):
            def fault(c,value):
                if c['case']=='missing_psql_control':
                    if action=='reason': value['reason']='CLIENT_EXCEPTION_UNCLASSIFIED'
                    if action=='skip': value['skipped']=True
                    if action=='missing': value.pop('phase')
            failure,payload,_=mock_controller(fault)
            self.assertIsInstance(failure,contracts.ContractFailure)
            self.assertEqual(payload['suite_status'],'FAILED')
            self.assertEqual(payload['framework_failure'],'CASE_CONTRACT_FAILED')
    def test_unknown_framework_exception_fails_without_text(self):
        def fault(c,value):
            if c['case']=='missing_psql_control':
                raise ValueError('SYNTHETIC_PRIVATE_VALUE')
        failure,payload,_=mock_controller(fault)
        self.assertIsInstance(failure,probe.ProbeFailure)
        self.assertEqual(payload['framework_failure'],'HARNESS_UNEXPECTED_EXCEPTION')
        self.assertNotIn('SYNTHETIC_PRIVATE_VALUE',json.dumps(payload))

class FrameworkTests(unittest.TestCase):
    def setUp(self): probe.OWNED.add(CID)
    def tearDown(self): probe.OWNED.discard(CID)
    def test_unit_runner_refuses_real_process_audit_event(self):
        with self.assertRaises(AssertionError):
            sys.audit('subprocess.Popen','docker',['docker','ps'],None,{})
    def test_probe_rethrows_probe_failure_for_negative_case(self):
        spec={'name':'missing_psql_control','user':'root','env':'missing_path','cwd':None}
        for module in (probe.client_legacy,probe.client_diagnostic):
            with patch.object(probe,'validate_docker',side_effect=probe.ProbeFailure('AUDIT_REJECTED')), \
                 patch.object(probe.subprocess,'Popen') as popen,self.assertRaises(probe.ProbeFailure):
                probe.probe(CID,module,spec)
            self.assertEqual(popen.call_count,0)
    def test_probe_unexpected_exception_does_not_return_stopped(self):
        spec={'user':'root','env':'missing_path','cwd':None}
        with patch.object(probe,'validate_docker',side_effect=ValueError('synthetic')), \
             self.assertRaises(probe.ProbeFailure):
            probe.probe(CID,probe.client_legacy,spec)
    def test_client_wait_timeout_forces_kill_and_second_wait(self):
        stop=probe.client_legacy.Stop
        session=types.SimpleNamespace(exchange=lambda *a:'',execute=lambda *a:(_ for _ in ()).throw(stop('NONEMPTY_STDERR')),close=lambda *a:None)
        module=types.SimpleNamespace(PsqlSession=lambda:session,Stop=stop,BEGIN='BEGIN;',SETS=(),os=os)
        process=unittest.mock.Mock()
        process.poll.return_value=None
        process.wait.side_effect=[probe.subprocess.TimeoutExpired('docker',.5),0]
        with patch.object(probe.subprocess,'Popen',return_value=process):
            actual=probe.probe(CID,module,{'user':'root','env':'missing_path','cwd':None})
        process.kill.assert_called_once()
        self.assertEqual(process.wait.call_count,2)
        self.assertEqual(actual['client_exit_code_before_cleanup'],'UNKNOWN')
    def test_failed_forced_cleanup_is_framework_error(self):
        stop=probe.client_legacy.Stop
        session=types.SimpleNamespace(exchange=lambda *a:'',execute=lambda *a:(_ for _ in ()).throw(stop('NONEMPTY_STDERR')),close=lambda *a:None)
        module=types.SimpleNamespace(PsqlSession=lambda:session,Stop=stop,BEGIN='BEGIN;',SETS=(),os=os)
        process=unittest.mock.Mock();process.poll.return_value=None
        process.wait.side_effect=probe.subprocess.TimeoutExpired('docker',.5)
        with patch.object(probe.subprocess,'Popen',return_value=process),self.assertRaises(probe.ProbeFailure):
            probe.probe(CID,module,{'user':'root','env':'missing_path','cwd':None})

class CleanupTests(unittest.TestCase):
    def run_cleanup(self,ids,responses):
        with tempfile.TemporaryDirectory() as directory:
            p=Path(directory)/'owned-containers.txt'
            p.write_text(''.join(x+'\n' for x in ids),encoding='ascii')
            clean={'HOME':str(Path(directory)/'home'),'DOCKER_CONFIG':str(Path(directory)/'docker'),'PATH':'/usr/bin:/bin'}
            with patch.dict(os.environ,clean,clear=True),patch.object(cleanup_owned.subprocess,'run',side_effect=responses) as run:
                summary=cleanup_owned.cleanup(p)
                return summary,run.call_count
    def inspected(self,cid,label='1'):
        return types.SimpleNamespace(returncode=0,stderr=b'',stdout=json.dumps([{'Id':cid,'Config':{'Labels':{'synthetic-pg-probe':label}}}]).encode())
    def test_only_owned_label_removed_and_absence_is_idempotent(self):
        result,calls=self.run_cleanup([CID,'b'*64],[self.inspected(CID),types.SimpleNamespace(returncode=0),
            types.SimpleNamespace(returncode=1,stderr=b'Error: No such object: '+b'b'*64+b'\n')])
        self.assertEqual(result,{'removed':1,'already_absent':1,'unconfirmed':0})
        self.assertEqual(calls,3)
    def test_daemon_error_is_not_assumed_absent_or_leaked(self):
        result,calls=self.run_cleanup([CID],[types.SimpleNamespace(returncode=1,stderr=b'SYNTHETIC_PRIVATE_DAEMON_ERROR')])
        self.assertEqual(result['unconfirmed'],1)
        self.assertEqual(calls,1)
        self.assertNotIn('SYNTHETIC_PRIVATE',json.dumps(result))
    def test_absence_for_other_object_is_not_accepted(self):
        result,_=self.run_cleanup([CID],[types.SimpleNamespace(returncode=1,stderr=b'Error: No such object: '+b'b'*64+b'\n')])
        self.assertEqual(result['unconfirmed'],1)
    def test_unowned_label_is_never_removed(self):
        result,calls=self.run_cleanup([CID],[self.inspected(CID,'other')])
        self.assertEqual(result['unconfirmed'],1)
        self.assertEqual(result['removed'],0)
        self.assertEqual(calls,1)
    def test_inspect_timeout_does_not_skip_other_cleanup_targets(self):
        result,calls=self.run_cleanup([CID,'b'*64],[probe.subprocess.TimeoutExpired('docker',3),
            self.inspected('b'*64),types.SimpleNamespace(returncode=0)])
        self.assertEqual(result,{'removed':1,'already_absent':0,'unconfirmed':1})
        self.assertEqual(calls,3)

class ImageTests(unittest.TestCase):
    def test_manifest_and_config_image_ids_are_labeled_not_equated(self):
        m=probe.IMAGE['image'].rsplit('@',1)[1]
        base={'RepoDigests':['postgres@'+m]}
        self.assertEqual(preflight_image.image_id_kind(dict(base,Id=m),probe.IMAGE),'manifest_digest')
        self.assertEqual(preflight_image.image_id_kind(dict(base,Id=probe.IMAGE['config_digest']),probe.IMAGE),'config_digest')
        with self.assertRaises(preflight_image.PreflightFailure):
            preflight_image.image_id_kind(dict(base,Id='sha256:'+'0'*64),probe.IMAGE)
    def test_wrong_manifest_binding_fails(self):
        with self.assertRaises(preflight_image.PreflightFailure):
            preflight_image.image_id_kind({'RepoDigests':[],'Id':probe.IMAGE['config_digest']},probe.IMAGE)
    def test_saved_configuration_hash_and_metadata_verified(self):
        config={'os':'linux','architecture':'amd64','config':{'Env':['PATH='+probe.IMAGE['path']],
                 'User':probe.IMAGE['default_user'],'WorkingDir':probe.IMAGE['default_workdir']}}
        raw=json.dumps(config).encode();digest=hashlib.sha256(raw).hexdigest()
        metadata=dict(probe.IMAGE,config_digest='sha256:'+digest)
        with tempfile.TemporaryDirectory() as directory:
            archive=Path(directory)/'image.tar'
            with tarfile.open(archive,'w') as tf:
                member=tarfile.TarInfo('blobs/sha256/'+digest);member.size=len(raw)
                tf.addfile(member,io.BytesIO(raw))
            self.assertEqual(preflight_image.verify_saved_config(archive,metadata),'sha256:'+digest)
            with self.assertRaises(preflight_image.PreflightFailure):
                preflight_image.verify_saved_config(archive,dict(metadata,path='/wrong'))
    def capability(self,available=True,warning=False):
        fields={'path':probe.IMAGE['path'],'psql_version':'psql (PostgreSQL) 17.9',
                'postgres_version':'postgres (PostgreSQL) 17.9','restricted_rc':'0' if available else '127',
                'warning':'1' if warning else '0','no_service_rc':'2','client_format':'1'}
        fields.update({'tool_'+p:'/usr/lib/postgresql/17/bin/'+p for p in ('initdb','pg_ctl','psql','postgres')})
        if available:fields['restricted_version']='psql (PostgreSQL) 17.9'
        return fields
    def encode(self,fields):
        return ''.join(k+'='+v+'\n' for k,v in fields.items()).encode()
    def test_pre_database_capability_profiles_are_finite(self):
        for available in (False,True):
            for warning in (False,True):
                result=preflight_image.parse_capabilities(self.encode(self.capability(available,warning)))
                self.assertIs(result['restricted_available'],available)
                self.assertIs(result['warning_present'],warning)
    def test_wrong_path_version_or_extra_field_fails_preflight(self):
        for k,v in (('path','/wrong'),('psql_version','psql (PostgreSQL) 17.9.1'),('restricted_rc','1'),('extra','unexpected')):
            fields=self.capability();fields[k]=v
            with self.assertRaises(preflight_image.PreflightFailure):
                preflight_image.parse_capabilities(self.encode(fields))

if __name__=='__main__':
    unittest.main(verbosity=2)
