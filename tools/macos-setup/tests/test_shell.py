import pathlib, subprocess, unittest, os, tempfile, json
ROOT=pathlib.Path(__file__).resolve().parents[1]
class ShellTests(unittest.TestCase):
 def test_help_requires_no_installation_or_credentials(self):
  p=subprocess.run(['/bin/bash',str(ROOT/'setup.sh'),'--help'],capture_output=True,text=True)
  self.assertEqual(p.returncode,0,p.stderr);self.assertIn('--check',p.stdout);self.assertIn('--configure',p.stdout)
 def test_unknown_flags_refused(self):
  p=subprocess.run(['/bin/bash',str(ROOT/'setup.sh'),'--silent-force-everything'],capture_output=True,text=True)
  self.assertNotEqual(p.returncode,0)
if __name__=='__main__':unittest.main()

class WrapperTests(unittest.TestCase):
 def test_wrapper_pins_root_and_label_and_ignores_inherited_runtime_overrides(self):
  with tempfile.TemporaryDirectory() as temp:
   root=pathlib.Path(temp).resolve()
   (root/'source/scripts').mkdir(parents=True)
   (root/'source/scripts/proxyctl.sh').write_text("#!/bin/bash\nprintf '%s\\n' \"$CODEX_PROXY_STATE_DIR\" \"${CODEX_PROXY_LABEL:-}\" \"${CODEX_PROXY_PORT:-unset}\" \"${CODEX_PROXY_DATA_DIR:-unset}\"\n")
   create=subprocess.run(['/bin/bash','-c','set -eu; ROOT="$1"; . "$2"; make_control','test',str(root),str(ROOT/'lib/install.sh')],capture_output=True,text=True)
   self.assertEqual(create.returncode,0,create.stderr)
   env=dict(os.environ,CODEX_PROXY_LABEL='local.other.gateway',CODEX_PROXY_PORT='9999',CODEX_PROXY_DATA_DIR='/other/data',CODEX_PROXY_STATE_DIR='/other')
   p=subprocess.run(['/bin/bash',str(root/'gatewayctl'),'status'],env=env,capture_output=True,text=True)
   self.assertEqual(p.returncode,0,p.stderr)
   self.assertEqual(p.stdout.splitlines(),[str(root),'local.codex-proxy.gateway','unset','unset'])

class DependencyTests(unittest.TestCase):
 def test_old_python_is_offered_upgrade_and_homebrew_binary_selected(self):
  import sys
  with tempfile.TemporaryDirectory() as temp:
   root=pathlib.Path(temp).resolve();fake=root/'bin';fake.mkdir();brewroot=root/'brew';brewroot.mkdir();calls=root/'calls'
   old=fake/'python3';old.write_text('#!/bin/bash\nexit 1\n');old.chmod(0o755)
   brew=fake/'brew';brew.write_text('''#!/bin/bash
case "$*" in
 --prefix|"--prefix python") printf '%s\\n' "$BREW_ROOT" ;;
 "install python")
  printf 'installed-python\\n' >> "$CALLS"
  mkdir -p "$BREW_ROOT/bin"
  ln -s "$REAL_PYTHON" "$BREW_ROOT/bin/python3" ;;
 *) exit 3 ;;
esac
''');brew.chmod(0o755)
   for tool in ['mise','codex','claude','xcode-select','lsof','launchctl','plutil','shasum']:
    p=fake/tool;p.write_text('#!/bin/bash\nexit 0\n');p.chmod(0o755)
   env=dict(os.environ,PATH=str(fake)+':/usr/bin:/bin',BREW_ROOT=str(brewroot),CALLS=str(calls),REAL_PYTHON=sys.executable)
   script='set -eu; HERE="$1"; . "$1/lib/install.sh"; require_platform() { :; }; confirm() { echo offered-python >> "$CALLS"; }; helper() { :; }; ensure_dependencies; printf "SELECTED=%s\\n" "$PYTHON"'
   p=subprocess.run(['/bin/bash','-c',script,'test',str(ROOT)],env=env,capture_output=True,text=True)
   self.assertEqual(p.returncode,0,p.stderr)
   self.assertEqual(calls.read_text().splitlines(),['offered-python','installed-python'])
   self.assertIn('SELECTED='+str(brewroot/'bin/python3'),p.stdout)

class VersionCommandTests(unittest.TestCase):
 def test_setup_help_lists_version_and_requires_a_root(self):
  help_text=subprocess.run(['/bin/bash',str(ROOT/'setup.sh'),'--help'],capture_output=True,text=True).stdout
  self.assertIn('--version',help_text)
  p=subprocess.run(['/bin/bash',str(ROOT/'setup.sh'),'--version'],capture_output=True,text=True)
  self.assertEqual(p.returncode,2,p.stderr)
 def test_main_version_runs_the_helper_without_platform_or_network_checks(self):
  script='set -eu; HERE="$1"; . "$1/lib/install.sh"; find_python() { PYTHON=true; return 0; }; helper() { printf "helper:%s:%s\\n" "$1" "$2"; }; main --version /some/root'
  p=subprocess.run(['/bin/bash','-c',script,'test',str(ROOT)],capture_output=True,text=True)
  self.assertEqual(p.returncode,0,p.stderr);self.assertEqual(p.stdout.strip(),'helper:version:/some/root')
 def test_wrapper_version_goes_to_this_installations_setup_not_proxyctl(self):
  with tempfile.TemporaryDirectory() as temp:
   root=pathlib.Path(temp).resolve();(root/'setup').mkdir();(root/'source/scripts').mkdir(parents=True)
   (root/'setup/setup.sh').write_text("#!/bin/bash\nprintf 'setup:%s\\n' \"$*\"\n")
   (root/'source/scripts/proxyctl.sh').write_text("#!/bin/bash\necho proxyctl-was-called\n")
   create=subprocess.run(['/bin/bash','-c','set -eu; ROOT="$1"; . "$2"; make_control','test',str(root),str(ROOT/'lib/install.sh')],capture_output=True,text=True)
   self.assertEqual(create.returncode,0,create.stderr)
   p=subprocess.run(['/bin/bash',str(root/'gatewayctl'),'version'],capture_output=True,text=True)
   self.assertEqual(p.returncode,0,p.stderr);self.assertEqual(p.stdout.strip(),'setup:--version '+str(root))
