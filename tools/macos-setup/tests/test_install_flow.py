"""Hermetic shell orchestration. Fake external tools; no real network/launchd/auth."""
import importlib.util, json, os, pathlib, pty, shutil, subprocess, sys, tempfile, textwrap, unittest
ROOT=pathlib.Path(__file__).resolve().parents[1]
FAKE_PROXY=r'''#!/usr/bin/env python3
import os,sys
from pathlib import Path
if sys.argv[1:3]==['keys','issue']:
 print('key='+'cdx_'+'z'*32+'\nid=test\nprefix=test')
elif sys.argv[1:3]==['auth','import']:
 assert Path(os.environ['DATA_DIR']).is_dir()
else: sys.exit(2)
'''
class InstallFlow(unittest.TestCase):
 def run_flow(self,stage,hostile_label=False):
  with tempfile.TemporaryDirectory() as folder:
   t=pathlib.Path(folder).resolve();home=t/'home';home.mkdir();(home/'.claude').mkdir()
   original=b'{"model":"sonnet","permissions":{"allow":["Read"]}}'
   (home/'.claude/settings.json').write_bytes(original)
   package=t/'package';(package/'lib').mkdir(parents=True)
   shutil.copy(ROOT/'lib/install.sh',package/'lib/install.sh')
   shutil.copy(ROOT/'setup.sh',package/'setup.sh')
   # This dependency boundary is mocked deliberately: the real health gate and
   # transaction are covered separately by the HTTP + helper tests.
   (package/'lib/setup_helpers.py').write_text('pass\n')
   (package/'payload/gateway').mkdir(parents=True)
   (package/'payload/agent-model-router').mkdir()
   (package/'payload/routing-policy.md').write_text('test policy')
   (package/'SOURCE-PROVENANCE.json').write_text('{"format":1}')
   (package/'payload/gateway/config.yaml').write_text('settings:\n')
   (package/'payload/gateway/scripts').mkdir()
   (package/'payload/gateway/scripts/proxyctl.sh').write_text('#!/bin/bash\nprintf \'%s\\n\' "${CODEX_PROXY_LABEL:-}" > "$SERVICE_LABEL_FILE"\nif [ "$FAIL_STAGE" = service ]; then echo service-start-failed >&2; exit 12; fi\nexit 0\n')
   fake=t/'fake';fake.mkdir();install=t/'install';counter=t/'calls'
   shim='''#!/bin/bash
case "$(basename "$0")" in
 mise)
  if [ "$1" = exec ]; then
   mkdir -p bin
   cp "$FAKE_PROXY" bin/codex-proxy
   printf '#!/bin/bash\\nexit 0\\n' > bin/claude-settings-preimage
   chmod +x bin/*
  fi ;;
 codex) mkdir -p "$CODEX_HOME"; printf '{}' > "$CODEX_HOME/auth.json" ;;
 claude) exit 0 ;;
 launchctl) exit 1 ;;
esac
'''
   for name in ['mise','codex','claude','launchctl']:
    p=fake/name;p.write_text(shim);p.chmod(0o755)
   proxy=t/'fake-proxy';proxy.write_text(FAKE_PROXY);proxy.chmod(0o755)
   harness=t/'harness.sh'
   harness.write_text('''#!/bin/bash
set -euo pipefail
umask 077
HERE="$PACKAGE"
. "$HERE/lib/install.sh"
ensure_dependencies() { PYTHON="$REAL_PYTHON"; }
helper() {
 echo "$1" >> "$CALLS"
 case "$1" in
 init)
   mkdir -p "$2"/{bin,data,backups,plugins,auth,logs}
   ;;
 config) printf 'settings:\\n' > "$2/config.yaml" ;;
 key-check) [ -s "$2/client-key.txt" ] ;;
 health) if [ "$FAIL_STAGE" = health ]; then echo health-gate-failed >&2; exit 13; fi ;;
 configure) echo configuration-reached ;;
 esac
}
install_fresh
''')
   master,slave=pty.openpty()
   env=dict(os.environ,HOME=str(home),PATH=str(fake)+':'+os.environ['PATH'],PACKAGE=str(package),REAL_PYTHON=sys.executable,FAKE_PROXY=str(proxy),CALLS=str(counter),FAIL_STAGE=stage,SERVICE_LABEL_FILE=str(t/'service-label'))
   if hostile_label: env['CODEX_PROXY_LABEL']='local.other.gateway'
   # Only stdin is a TTY; capture logs, never echo typed input back to a user.
   proc=subprocess.Popen(['/bin/bash',str(harness)],env=env,stdin=slave,stdout=subprocess.PIPE,stderr=subprocess.PIPE)
   os.close(slave)
   os.write(master,(str(install)+'\n12415\nlocal\nmac2\n0.164.0\nYES\nlogin\nlogin\nYES\n').encode())
   try:out,err=proc.communicate(timeout=30)
   finally:os.close(master)
   if hostile_label:
    self.assertEqual((t/'service-label').read_text().strip(),'local.codex-proxy.gateway')
   self.assertEqual((home/'.claude/settings.json').read_bytes(),original)
   if stage in ('service','health'):
    self.assertNotEqual(proc.returncode,0)
    self.assertNotIn('configure',counter.read_text())
    self.assertIn((stage+'-'+('start-failed' if stage=='service' else 'gate-failed')).encode(),err)
   else:
    self.assertEqual(proc.returncode,0,err)
    events=counter.read_text().splitlines()
    self.assertLess(events.index('key-check'),events.index('health'))
    self.assertLess(events.index('health'),events.index('configure'))
    self.assertEqual((install/'setup/SOURCE-PROVENANCE.json').read_text(),'{"format":1}')
   self.assertNotIn(('cdx_'+'z'*32).encode(),out+err)
 def test_service_failure_never_reaches_settings_configuration(self): self.run_flow('service')
 def test_health_failure_never_reaches_settings_configuration(self): self.run_flow('health')
 def test_successful_shell_flow_orders_key_health_and_configuration(self): self.run_flow('none')

 def test_inherited_label_cannot_redirect_service_install(self): self.run_flow('none',hostile_label=True)
