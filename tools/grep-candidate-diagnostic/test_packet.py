import importlib.util
import json
from pathlib import Path
import subprocess
import unittest
from unittest import mock

HERE=Path(__file__).resolve().parent
spec=importlib.util.spec_from_file_location('reader',HERE/'existing_logs_review_only.py');reader=importlib.util.module_from_spec(spec);spec.loader.exec_module(reader)
spec=importlib.util.spec_from_file_location('overlay',HERE/'overlay.py');overlay=importlib.util.module_from_spec(spec);spec.loader.exec_module(overlay)

class TestNPacket(unittest.TestCase):
 def test_overlay_inverse_and_exact_base(self):
  overlay.generate()
  for rel,patches in overlay.PATCHES.items():
   actual=(overlay.ROOT/rel).read_bytes()
   base=subprocess.check_output(['git','show','de5c031724e0b8679d28dd0af5993a30e8b2e900:'+rel],cwd=overlay.ROOT)
   self.assertEqual(actual.replace(b'\r\n',b'\n'),base.replace(b'\r\n',b'\n'))
   edited=(overlay.OUT/Path(rel).name).read_text()
   for old,new in reversed(patches):edited=edited.replace(new,old)
   self.assertEqual(edited,actual.decode().replace('\r\n','\n'))
 def test_default_excluded_and_no_unsafe_projection(self):
  for name in ['portal_grep_candidate_diag.go','portal_grep_candidate_diag_test.go','portal_grep_candidate_diag_direct_test.go']:
   text=(overlay.ROOT/'internal/application/service'/name).read_text(encoding='utf-8-sig')
   self.assertTrue(text.startswith('//go:build portal_grep_candidate_diag\n'))
  text=(overlay.ROOT/'internal/application/service/portal_grep_candidate_diag.go').read_text()
  self.assertNotIn('.Error()',text);self.assertNotIn('fmt.',text);self.assertNotIn('json:',text)
  for banned in ['errors.Is(', 'errors.As(', '.Unwrap(', '.SQLState(', 'reflect.', 'recover()', 'go func']:
   self.assertNotIn(banned,text)
  self.assertIn('state != nil',text);self.assertIn('state.Code',text)
 def test_actual_search_pattern_not_classifier_only(self):
  text=(overlay.ROOT/'internal/application/service/portal_grep_candidate_diag_test.go').read_text()
  self.assertIn('s.SearchPattern(',text)
  self.assertIn('globalPortalSearchFixture(t, 1)',text)
  self.assertIn('access.GuardPortalRetrieval(execution',text)
 def test_app_fixed_alias_and_no_payload_export(self):
  synthetic_request='SYNTHETIC_N_REQUEST_ONLY'
  obj={'request':synthetic_request,'failure':{'stage':'candidate_retrieval','cause':'unknown_execution_error','sql_state':'57014'},'PRIVATE':'SECRET'}
  raw=('2026-11-30T00:42:30.123Z [PersonalMCPPerf] '+json.dumps(obj)+'\n').encode()
  with mock.patch.dict(reader.TRACES,{reader.hashlib.sha256(synthetic_request.encode()).hexdigest():'I13'},clear=True):
   result=reader.reduce_bytes('app',raw)
  self.assertEqual(1,result['matched']);self.assertIn('I13|candidate_retrieval|unknown_execution_error|57014',result['counts'])
  self.assertNotIn('SECRET',json.dumps(result));self.assertNotIn(obj['request'],json.dumps(result))
  for request,want in [('S'*128,1),('S'*129,0),(None,0),(7,0)]:
   key=reader.hashlib.sha256((request if isinstance(request,str) else 'unused-synthetic').encode()).hexdigest()
   sample=('2026-11-30T00:42:30Z [PersonalMCPPerf] '+json.dumps({'request':request})+'\n').encode()
   with mock.patch.dict(reader.TRACES,{key:'I13'},clear=True):
    self.assertEqual(want,reader.reduce_bytes('app',sample)['matched'])
 def test_pg_statement_is_not_error_code(self):
  raw=b'2026-11-30T00:42:30Z {"statement":"SELECT 57014","message":"private"}\n'
  result=reader.reduce_bytes('postgres',raw)
  self.assertEqual(0,result['matched']);self.assertEqual(1,result['parse_unknown'])
 def test_cancel_is_not_timeout(self):
  self.assertEqual('SERVER_CANCEL_UNSPECIFIED',reader.category('57014','other'))
  self.assertEqual('SERVER_STATEMENT_TIMEOUT_EXPLICIT',reader.category('57014','canceling statement due to statement timeout'))
 def test_truncation_unknown_and_closed_fields(self):
  raw=b'2026-11-30T00:42:30Z {"sql_state_code":"ABCDE","message":"SECRET"}\n'
  result=reader.reduce_bytes('postgres',raw,True)
  self.assertTrue(result['truncated']);self.assertEqual('UNKNOWN',result['coverage'])
  self.assertEqual({'UNATTRIBUTED_WINDOW|OTHER_SQLSTATE|OTHER_TYPED_DB':1},result['counts'])
  self.assertNotIn('SECRET',json.dumps(result))
 def test_wrapper_not_executed_by_packet(self):
  with mock.patch.object(reader.subprocess,'Popen',side_effect=AssertionError('no docker invocation')):
   self.assertEqual('UNKNOWN',reader.reduce_bytes('app',b'').get('coverage'))

if __name__=='__main__':unittest.main(verbosity=2)
