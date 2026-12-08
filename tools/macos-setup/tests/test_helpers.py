import copy, hashlib, importlib.util, json, os, pathlib, stat, tempfile, unittest
P=pathlib.Path(__file__).resolve().parents[1]
spec=importlib.util.spec_from_file_location('helpers',P/'lib/setup_helpers.py')
h=importlib.util.module_from_spec(spec);spec.loader.exec_module(h)
KEY='cdx_'+'a'*32
PLUGIN='/Users/test/.codex-proxy/plugins/agent-model-router'
POLICY='# Sub-agent routing\n<!-- agent-model-routing:v1 -->\n```json\n{}\n```\n<!-- /agent-model-routing -->\n'

class SettingsTests(unittest.TestCase):
 def test_merge_preserves_nested_settings_headers_and_plugin_paths(self):
  old={'model':'opus','hooks':{'Stop':[{'hooks':[]}]},'permissions':{'allow':['Read']},'env':{'OTHER':'1','ANTHROPIC_CUSTOM_HEADERS':'X-Team: internal\nx-codex-proxy-key: old','CLAUDE_CODE_PLUGIN_DIRS':'/a:/b'},'pluginConfigs':{'other':{'options':{'x':True}}}}
  original=copy.deepcopy(old)
  got=h.merge_settings(old,KEY,10001,PLUGIN)
  self.assertEqual(old,original)
  for k in ['model','hooks','permissions']:self.assertEqual(got[k],old[k])
  self.assertEqual(got['env']['OTHER'],'1')
  self.assertEqual(got['env']['ANTHROPIC_CUSTOM_HEADERS'],'X-Team: internal\nX-Codex-Proxy-Key: '+KEY)
  self.assertEqual(got['env']['CLAUDE_CODE_PLUGIN_DIRS'],'/a:/b:'+PLUGIN)
  self.assertEqual(got['pluginConfigs']['other'],old['pluginConfigs']['other'])
  self.assertNotIn('CLAUDE_CODE_MAX_CONTEXT_TOKENS',got['env'])
 def test_auth_overrides_require_explicit_consent(self):
  d={'env':{'ANTHROPIC_API_KEY':'private','ANTHROPIC_MODEL':'x'}}
  with self.assertRaises(h.SetupError):h.merge_settings(d,KEY,10001,PLUGIN)
  out=h.merge_settings(d,KEY,10001,PLUGIN,remove_overrides=True)
  self.assertNotIn('ANTHROPIC_API_KEY',out['env']);self.assertNotIn('ANTHROPIC_MODEL',out['env'])
 def test_reject_nonobject_settings_invalid_headers_and_router_conflicts(self):
  for d in [[],{'env':[]},{'env':{'ANTHROPIC_CUSTOM_HEADERS':'Authorization: Bearer private'}},{'pluginConfigs':{'agent-model-router':{'options':{'enabled':False}}}}]:
   with self.subTest(d=d),self.assertRaises(h.SetupError):h.merge_settings(d,KEY,10001,PLUGIN)
 def test_duplicate_proxy_headers_collapsed_but_bad_keys_refused(self):
  out=h.merge_settings({'env':{'ANTHROPIC_CUSTOM_HEADERS':'x-codex-proxy-key: x\nX-Codex-Proxy-Key: y'}},KEY,10001,PLUGIN)
  self.assertEqual(out['env']['ANTHROPIC_CUSTOM_HEADERS'],'X-Codex-Proxy-Key: '+KEY)
  for key in ['','abc','cdx_abc\nInjected: x']:
   with self.assertRaises(h.SetupError):h.merge_settings({},key,10001,PLUGIN)
 def test_global_instructions_append_never_replace(self):
  old='# Rules\nNever push.\n'
  self.assertTrue(h.merge_instructions(old,POLICY).startswith(old))
  for text in ['## Sub-agent model preferences\nold',POLICY]:
   with self.assertRaises(h.SetupError):h.merge_instructions(text,POLICY)

class GateTests(unittest.TestCase):
 def data(self):
  health={'ok':True,'startup_id':'a'*32}
  ready={'ok':True,'providers':[{'name':'pro','status':'ok'},{'name':'enterprise','status':'ok'}]}
  catalog={'data':[{'id':'gpt-claude-pro-6-1-sol-normal'},{'id':'gpt-claude-pro-6-astra-normal'},{'id':'gpt-claude-pro-6-1-terra-normal'},{'id':'gpt-claude-ent-6-1-sol-normal'}]}
  return health,ready,catalog
 def test_valid_ready_requires_both_providers_and_router_models(self):h.validate_readiness(*self.data())
 def test_local_readiness_alone_is_not_success(self):
  a,b,c=self.data();b['providers'][1]['status']='pending'
  with self.assertRaises(h.SetupError):h.validate_readiness(a,b,c)
 def test_missing_routing_model_or_enterprise_catalog_refused(self):
  # sol, astra and terra are what the routing policy names; the last entry proves Enterprise.
  for idx in [0,1,2,3]:
   a,b,c=self.data();c['data'].pop(idx)
   with self.assertRaises(h.SetupError):h.validate_readiness(a,b,c)

class FilesTests(unittest.TestCase):
 def setUp(self):self.tmp=tempfile.TemporaryDirectory();self.addCleanup(self.tmp.cleanup);self.root=pathlib.Path(self.tmp.name).resolve()
 def test_safe_path_rejects_links_and_unsafe_or_relative_paths(self):
  d=self.root/'dir';d.mkdir();(self.root/'link').symlink_to(d)
  self.assertEqual(h.safe_path(str(d)),d)
  for p in [str(self.root/'link'/'new'),'/','relative',str(self.root/'with space')]:
   with self.assertRaises(h.SetupError):h.safe_path(p)
 def test_compare_and_swap_and_restore_preserve_concurrent_edits(self):
  p=self.root/'settings.json';p.write_bytes(b'original');os.chmod(p,0o640)
  before=h.snapshot(p)
  h.replace_checked(p,before,b'installed')
  self.assertEqual(p.read_bytes(),b'installed');self.assertEqual(stat.S_IMODE(p.stat().st_mode),0o600)
  p.write_bytes(b'user edits')
  with self.assertRaises(h.SetupError):h.replace_checked(p,dict(before,body=b'installed'),b'original')
  self.assertEqual(p.read_bytes(),b'user edits')
 def test_manifest_detects_modified_missing_extra_and_symlink_payload(self):
  p=self.root/'payload.txt';p.write_bytes(b'ok')
  (self.root/'manifest.json').write_text(json.dumps({'files':{'payload.txt':hashlib.sha256(b'ok').hexdigest()}}))
  h.verify_manifest(self.root)
  p.write_bytes(b'changed')
  with self.assertRaises(h.SetupError):h.verify_manifest(self.root)
  p.write_bytes(b'ok');extra=self.root/'extra';extra.write_bytes(b'x')
  with self.assertRaises(h.SetupError):h.verify_manifest(self.root)
  extra.unlink();p.unlink();p.symlink_to(self.root/'missing')
  with self.assertRaises(h.SetupError):h.verify_manifest(self.root)
if __name__=='__main__':unittest.main()

class TransactionTests(FilesTests):
 def setup_home(self):
  home=self.root/'home';home.mkdir();return home
 def test_rollback_restores_original_bytes_modes_and_absence(self):
  home=self.setup_home();s=home/'settings.json';s.write_bytes(b'{"old":1}');os.chmod(s,0o640)
  txn=self.root/'backup'
  h.prepare_transaction(home,txn,b'{"new":2}',b'# New policy\n')
  h.replace_checked(s,h.snapshot(s),b'{"new":2}')
  h.replace_checked(home/'CLAUDE.md',h.snapshot(home/'CLAUDE.md'),b'# New policy\n')
  h.rollback_transaction(txn,home)
  self.assertEqual(s.read_bytes(),b'{"old":1}');self.assertEqual(stat.S_IMODE(s.stat().st_mode),0o640)
  self.assertFalse((home/'CLAUDE.md').exists());self.assertEqual(stat.S_IMODE(txn.stat().st_mode),0o700)
 def test_conflict_in_second_file_leaves_both_files_untouched(self):
  home=self.setup_home();s=home/'settings.json';m=home/'CLAUDE.md'
  s.write_bytes(b'old s');m.write_bytes(b'old m');txn=self.root/'backup'
  h.prepare_transaction(home,txn,b'new s',b'new m')
  s.write_bytes(b'new s');m.write_bytes(b'user changed instructions')
  with self.assertRaises(h.SetupError):h.rollback_transaction(txn,home)
  self.assertEqual(s.read_bytes(),b'new s');self.assertEqual(m.read_bytes(),b'user changed instructions')
 def test_partial_install_rolls_back_only_written_file(self):
  home=self.setup_home();s=home/'settings.json';s.write_bytes(b'old');txn=self.root/'backup'
  h.prepare_transaction(home,txn,b'new',b'routing')
  h.replace_checked(home/'CLAUDE.md',h.snapshot(home/'CLAUDE.md'),b'routing')
  h.rollback_transaction(txn,home)
  self.assertEqual(s.read_bytes(),b'old');self.assertFalse((home/'CLAUDE.md').exists())
 def test_failing_service_gate_never_touches_global_files(self):
  from unittest.mock import patch
  home=self.setup_home();s=home/'settings.json';s.write_bytes(b'{"model":"sonnet"}')
  with patch.object(h,'health_gate',side_effect=h.SetupError('not healthy')):
   with self.assertRaises(h.SetupError):h.configure(self.root,home)
  self.assertEqual(s.read_bytes(),b'{"model":"sonnet"}')
 def test_duplicate_settings_keys_fail(self):
  with self.assertRaises(h.SetupError):h.json_load('{"env":{},"env":{}}')

class ConfigureFlowTests(FilesTests):
 def fixture(self):
  root=self.root/'install';root.mkdir();(root/'backups').mkdir();(root/'setup/payload').mkdir(parents=True)
  home=self.root/'claude';home.mkdir();(home/'settings.json').write_text('{"model":"opus","hooks":{"Stop":[]}}')
  (home/'CLAUDE.md').write_text('# Existing\nDo not push.\n')
  (root/'installation.json').write_text(json.dumps({'format':1,'root':str(root),'port':12345}))
  (root/'client-key.txt').write_text('key='+KEY+'\nid=local\n')
  (root/'setup/payload/routing-policy.md').write_text(POLICY)
  return root,home
 def test_successful_configure_preserves_originals_and_provides_rollback(self):
  from unittest.mock import patch
  root,home=self.fixture();before={p.name:p.read_bytes() for p in home.iterdir()};steps=[]
  with patch.object(h,'health_gate',return_value=['models']),patch.object(h,'helper_run',side_effect=lambda r,args:steps.append(args[0])):
   txn=h.configure(root,home)
  self.assertEqual(steps,['capture','seal-current','verify'])
  got=json.loads((home/'settings.json').read_bytes());self.assertEqual(got['model'],'opus');self.assertEqual(got['hooks'],{'Stop':[]})
  self.assertEqual(got['env']['ANTHROPIC_BASE_URL'],'http://127.0.0.1:12345/anthropic')
  h.rollback_transaction(txn,home)
  self.assertEqual({p.name:p.read_bytes() for p in home.iterdir()},before)
 def test_seal_failure_restores_both_preimages(self):
  from unittest.mock import patch
  root,home=self.fixture();before={p.name:p.read_bytes() for p in home.iterdir()}
  def fail(root,args):
   if args[0]=='seal-current':raise h.SetupError('offline check failed')
  with patch.object(h,'health_gate',return_value=[]),patch.object(h,'helper_run',side_effect=fail):
   with self.assertRaises(h.SetupError):h.configure(root,home)
  self.assertEqual({p.name:p.read_bytes() for p in home.iterdir()},before)
 def test_preflight_refusal_does_not_write_globals(self):
  from unittest.mock import patch
  root,home=self.fixture();before={p.name:p.read_bytes() for p in home.iterdir()}
  with patch.object(h,'health_gate',return_value=[]),patch.object(h,'helper_run',side_effect=h.SetupError('settings_writer_active')):
   with self.assertRaises(h.SetupError):h.configure(root,home)
  self.assertEqual({p.name:p.read_bytes() for p in home.iterdir()},before)
 def test_forced_subagent_model_refused_before_settings_are_saved(self):
  with self.assertRaises(h.SetupError):h.merge_settings({'env':{'CLAUDE_CODE_SUBAGENT_MODEL_FORCE':'1'}},KEY,10001,PLUGIN)

class HTTPTests(unittest.TestCase):
 def test_real_loopback_health_and_catalog_headers_without_inference(self):
  import http.server, threading
  seen=[]
  class Handler(http.server.BaseHTTPRequestHandler):
   def log_message(self,*args): pass
   def do_GET(self):
    seen.append((self.path,self.headers.get('X-Codex-Proxy-Key')))
    if self.path=='/redirect':
     self.send_response(302);self.send_header('Location','/elsewhere');self.end_headers();return
    self.send_response(200);self.send_header('Content-Type','application/json');self.end_headers();self.wfile.write(b'{"ok":true}')
  with http.server.HTTPServer(('127.0.0.1',0),Handler) as server:
   thread=threading.Thread(target=server.serve_forever,daemon=True);thread.start()
   try:
    url='http://127.0.0.1:'+str(server.server_port)
    self.assertTrue(h.get_json(url+'/health')['ok'])
    self.assertTrue(h.get_json(url+'/models',KEY)['ok'])
    with self.assertRaises(h.SetupError):h.get_json(url+'/redirect',KEY)
    self.assertEqual([p for p,key in seen],['/health','/models','/redirect'])
    self.assertIsNone(seen[0][1]);self.assertEqual(seen[1][1],KEY)
   finally:server.shutdown();thread.join()

class InitializationTests(FilesTests):
 def test_existing_root_is_never_modified(self):
  root=self.root/'existing';root.mkdir();(root/'sentinel').write_bytes(b'keep')
  with self.assertRaises(h.SetupError):h.init_root(root,12001,'owner','mac','0.164.0')
  self.assertEqual((root/'sentinel').read_bytes(),b'keep')
 def test_port_holder_is_not_stopped(self):
  import socket
  with socket.socket() as sock:
   sock.bind(('127.0.0.1',0));sock.listen()
   root=self.root/'new'
   with self.assertRaises(h.SetupError):h.init_root(root,sock.getsockname()[1],'owner','mac','0.164.0')
   self.assertFalse(root.exists())
   self.assertGreater(sock.fileno(),-1)
 def test_loaded_job_without_plist_refuses_new_install(self):
  from unittest.mock import patch
  from types import SimpleNamespace
  fakehome=self.root/'home';fakehome.mkdir()
  root=fakehome/'gateway'
  with patch.object(h.Path,'home',return_value=fakehome),patch.object(h.subprocess,'run',return_value=SimpleNamespace(returncode=0)):
   with self.assertRaises(h.SetupError):h.init_root(root,12035,'owner','mac','0.164.0')
  self.assertFalse(root.exists())

class PortablePathTests(FilesTests):
 def test_colon_in_install_or_plugin_path_is_rejected(self):
  with self.assertRaises(h.SetupError):h.safe_path(str(self.root/'gateway:pro'))
  with self.assertRaises(h.SetupError):h.merge_settings({},KEY,10001,'/Users/test/gateway:pro/plugins/agent-model-router')

class RetryTests(ConfigureFlowTests):
 def test_configure_can_retry_after_successful_automatic_rollback(self):
  from unittest.mock import patch
  root,home=self.fixture();once=[True]
  def seal_fail(root,args):
   if args[0]=='seal-current' and once[0]:
    once[0]=False;raise h.SetupError('seal failure')
  with patch.object(h,'health_gate',return_value=[]),patch.object(h,'helper_run',side_effect=seal_fail):
   with self.assertRaises(h.SetupError):h.configure(root,home)
   self.assertFalse((root/'configure-backup.txt').exists())
   result=h.configure(root,home)
  self.assertTrue(result.is_dir())
  self.assertEqual(len(list((root/'backups').glob('claude-setup-*'))),2)
 def test_explicit_restore_retires_active_pointer_but_keeps_backup(self):
  from unittest.mock import patch
  root,home=self.fixture()
  with patch.object(h,'health_gate',return_value=[]),patch.object(h,'helper_run',return_value=None):
   first=h.configure(root,home)
   h.restore(root,home)
   self.assertTrue(first.is_dir());self.assertFalse((root/'configure-backup.txt').exists())
   second=h.configure(root,home)
   self.assertNotEqual(first,second)
 def test_conflicted_restore_keeps_active_pointer(self):
  from unittest.mock import patch
  root,home=self.fixture()
  with patch.object(h,'health_gate',return_value=[]),patch.object(h,'helper_run',return_value=None):
   txn=h.configure(root,home)
   (home/'CLAUDE.md').write_text('# New user edits\n')
   with self.assertRaises(h.SetupError):h.restore(root,home)
   self.assertEqual((root/'configure-backup.txt').read_text().strip(),str(txn))
   self.assertEqual((home/'CLAUDE.md').read_text(),'# New user edits\n')

class VersionTests(unittest.TestCase):
 def setUp(self):
  self.tmp=tempfile.TemporaryDirectory();self.addCleanup(self.tmp.cleanup);self.root=pathlib.Path(self.tmp.name).resolve()
  (self.root/'installation.json').write_text(json.dumps({'format':1,'root':str(self.root),'port':10001,'user':'u','device':'d','version':'0.164.0','label':'x'}))
  (self.root/'setup').mkdir();(self.root/'plugins/agent-model-router/.claude-plugin').mkdir(parents=True)
  (self.root/'setup/SOURCE-PROVENANCE.json').write_text(json.dumps({'format':1,'gateway_commit':'a'*40}))
  (self.root/'plugins/agent-model-router/.claude-plugin/plugin.json').write_text(json.dumps({'name':'agent-model-router','version':'0.2.0'}))
 def fields(self):
  return dict(line.split(': ',1) for line in h.version_report(self.root))
 def test_report_names_package_commit_router_and_compatibility_version(self):
  f=self.fields()
  self.assertEqual(f['package commit'],'a'*40)
  self.assertEqual(f['router plugin'],'0.2.0')
  self.assertEqual(f['codex compatibility version'],'0.164.0')
  self.assertRegex(f['package fingerprint'],r'^[0-9a-f]{12}$')
 def test_fingerprint_changes_when_the_package_provenance_changes(self):
  before=self.fields()['package fingerprint']
  (self.root/'setup/SOURCE-PROVENANCE.json').write_text(json.dumps({'format':1,'gateway_commit':'b'*40}))
  self.assertNotEqual(before,self.fields()['package fingerprint'])
 def test_installation_without_provenance_reports_unknown_not_an_error(self):
  (self.root/'setup/SOURCE-PROVENANCE.json').unlink()
  f=self.fields()
  self.assertIn('unknown',f['package commit']);self.assertEqual(f['package fingerprint'],'unknown')
  self.assertEqual(f['router plugin'],'0.2.0')
 def test_missing_plugin_manifest_reports_unknown_router(self):
  (self.root/'plugins/agent-model-router/.claude-plugin/plugin.json').unlink()
  self.assertEqual(self.fields()['router plugin'],'unknown')
 def test_malformed_provenance_is_refused_not_guessed(self):
  (self.root/'setup/SOURCE-PROVENANCE.json').write_text(json.dumps({'format':1,'gateway_commit':'not-a-commit'}))
  with self.assertRaises(h.SetupError):h.version_report(self.root)
 def test_unrecognized_root_is_refused(self):
  (self.root/'installation.json').unlink()
  with self.assertRaises(h.SetupError):h.version_report(self.root)
