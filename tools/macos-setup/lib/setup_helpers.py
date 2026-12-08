#!/usr/bin/env python3
"""Target-machine helper. Standard library only; never print secret values."""
import argparse
import base64
import copy
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import stat
import subprocess
import sys
import tempfile
import time
import urllib.request
import uuid

class SetupError(Exception):
    pass

OVERRIDES = ('ANTHROPIC_API_KEY', 'ANTHROPIC_AUTH_TOKEN', 'ANTHROPIC_MODEL', 'ANTHROPIC_DEFAULT_MODEL')
MARKER = '<!-- agent-model-routing:v1 -->'


def safe_path(value):
    p = Path(value)
    if not p.is_absolute() or p == Path('/') or not re.fullmatch(r'/[A-Za-z0-9_./+@,=~-]+', str(p)):
        raise SetupError('Use an absolute path without spaces, colons or shell characters; root is forbidden.')
    if '..' in p.parts or p.resolve() != p:
        raise SetupError('Use a canonical path without symlinks or .. components.')
    for part in [p, *p.parents]:
        if part.is_symlink():
            raise SetupError('Symlink paths are refused.')
    return p


def object_value(value, field):
    if not isinstance(value, dict):
        raise SetupError(field + ' must be a JSON object; no changes made.')
    return value


def json_load(raw):
    def pairs(items):
        out = {}
        for k, v in items:
            if k in out:
                raise SetupError('Duplicate JSON keys are refused.')
            out[k] = v
        return out
    try:
        return json.loads(raw, object_pairs_hook=pairs)
    except (ValueError, UnicodeError):
        raise SetupError('Malformed JSON; repair it before setup.') from None


def merge_settings(existing, key, port, plugin, remove_overrides=False):
    object_value(existing, 'Settings')
    if not re.fullmatch(r'cdx_[A-Za-z0-9_-]{20,200}', key):
        raise SetupError('Client key format invalid.')
    if not isinstance(port, int) or not 1 <= port <= 65535:
        raise SetupError('Port must be 1..65535.')
    safe_path(plugin)
    out = copy.deepcopy(existing)
    env = object_value(out.setdefault('env', {}), 'Settings env')
    if not all(isinstance(v, str) for v in env.values()):
        raise SetupError('Settings env values must be strings.')
    forced = env.get('CLAUDE_CODE_SUBAGENT_MODEL_FORCE', '').lower()
    if forced not in ('', '0', 'false', 'off', 'no'):
        raise SetupError('CLAUDE_CODE_SUBAGENT_MODEL_FORCE conflicts with per-category routing; remove it manually.')
    if any(k in env for k in OVERRIDES) and not remove_overrides:
        raise SetupError('Conflicting auth/model env entries: consent to remove them is required.')
    for k in OVERRIDES:
        env.pop(k, None)
    lines = []
    for line in env.get('ANTHROPIC_CUSTOM_HEADERS', '').splitlines():
        if not line.strip():
            continue
        name, sep, value = line.partition(':')
        if not sep or not re.fullmatch(r'[A-Za-z0-9-]+', name.strip()):
            raise SetupError('Malformed custom header; repair manually.')
        if name.strip().lower() in ('authorization', 'x-api-key'):
            raise SetupError('Custom Authorization/x-api-key overrides must be removed manually.')
        if name.strip().lower() != 'x-codex-proxy-key':
            lines.append(line)
    lines.append('X-Codex-Proxy-Key: ' + key)
    env['ANTHROPIC_CUSTOM_HEADERS'] = '\n'.join(lines)
    env['ANTHROPIC_BASE_URL'] = 'http://127.0.0.1:%d/anthropic' % port
    env['CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY'] = '1'
    dirs = [d for d in env.get('CLAUDE_CODE_PLUGIN_DIRS', '').split(os.pathsep) if d]
    if plugin not in dirs:
        dirs.append(plugin)
    env['CLAUDE_CODE_PLUGIN_DIRS'] = os.pathsep.join(dirs)
    plugins = object_value(out.setdefault('pluginConfigs', {}), 'pluginConfigs')
    if 'agent-model-router' in plugins or 'agent-model-router@inline' in plugins:
        raise SetupError('An existing agent-model-router configuration requires a manual merge.')
    plugins['agent-model-router'] = {'options': {'enabled': True}}
    return out


def merge_instructions(existing, policy):
    if MARKER in existing or re.search(r'^## .*([Ss]ub-agent model|[Aa]gent.*routing)', existing, re.M):
        raise SetupError('Existing global model-routing policy: merge manually; do not duplicate it.')
    return existing + ('\n\n' if existing else '') + policy


def snapshot(path):
    p = safe_path(str(path))
    if not p.exists():
        return {'body': None, 'mode': None, 'identity': None}
    info = p.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.getuid() or info.st_size > 4 * 1024 * 1024:
        raise SetupError('Target must be an owned, bounded, regular file without hard links.')
    body = p.read_bytes()
    after = p.lstat()
    identity = lambda s: (s.st_dev, s.st_ino, s.st_mtime_ns, s.st_size, s.st_mode)
    if identity(info) != identity(after):
        raise SetupError('File changed while reading; retry after closing its writers.')
    return {'body': body, 'mode': stat.S_IMODE(info.st_mode), 'identity': identity(info)}


def replace_checked(path, expected, body, mode=0o600):
    path = safe_path(str(path))
    if snapshot(path) != expected:
        raise SetupError('Concurrent edit detected; refusing to overwrite it.')
    if body is None:
        if path.exists():
            path.unlink()
        return
    fd, name = tempfile.mkstemp(prefix='.' + path.name + '-', dir=path.parent)
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, 'wb') as f:
            f.write(body); f.flush(); os.fsync(f.fileno())
        if snapshot(path) != expected:
            raise SetupError('Concurrent edit detected before atomic replacement.')
        os.replace(name, path)
        parent = os.open(path.parent, os.O_RDONLY)
        try: os.fsync(parent)
        finally: os.close(parent)
    finally:
        if os.path.exists(name): os.unlink(name)


def write_private(path, body):
    p = safe_path(str(path))
    if p.exists():
        raise SetupError('Refusing to overwrite an existing generated file.')
    replace_checked(p, snapshot(p), body)


def validate_readiness(health, ready, catalog):
    if health.get('ok') is not True or ready.get('ok') is not True:
        raise SetupError('Gateway local health/readiness failed; Claude settings are untouched.')
    providers = {x.get('name'): x.get('status') for x in ready.get('providers', [])}
    if any(providers.get(n) != 'ok' for n in ('pro', 'enterprise')):
        raise SetupError('Both Codex providers must be ok; local readiness alone is not enough.')
    ids = {m.get('id') for m in catalog.get('data', [])}
    required = {'gpt-claude-pro-6-1-sol-normal', 'gpt-claude-pro-6-astra-normal', 'gpt-claude-pro-6-1-terra-normal'}
    if not required.issubset(ids) or not any(str(i).startswith('gpt-claude-ent-') for i in ids):
        raise SetupError('Required Pro routing models or Enterprise catalog missing. Check catalog version/access before configuring Claude.')


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        raise SetupError('Gateway redirect refused; no client key forwarded.')


def get_json(url, key=None):
    headers = {} if key is None else {'X-Codex-Proxy-Key': key}
    # Never send loopback credentials through a shell/global HTTP proxy.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        with opener.open(urllib.request.Request(url, headers=headers), timeout=10) as response:
            raw = response.read(8 * 1024 * 1024 + 1)
        if len(raw) > 8 * 1024 * 1024:
            raise SetupError('Gateway response exceeds bound.')
        return object_value(json_load(raw), 'Gateway response')
    except SetupError:
        raise
    except Exception:
        raise SetupError('Gateway check failed; no settings changed. Use gatewayctl status/logs.') from None


def client_key(root):
    lines = snapshot(root/'client-key.txt')['body']
    if lines is None:
        raise SetupError('Client key file absent.')
    values = [x[4:] for x in lines.decode().splitlines() if x.startswith('key=')]
    if len(values) != 1 or not re.fullmatch(r'cdx_[A-Za-z0-9_-]{20,200}', values[0]):
        raise SetupError('Generated client key output invalid.')
    return values[0]


def install_state(root):
    root = safe_path(str(root))
    raw = snapshot(root/'installation.json')['body']
    if raw is None:
        raise SetupError('Not a recognized setup installation.')
    d = object_value(json_load(raw), 'Installation')
    if d.get('format') != 1 or d.get('root') != str(root) or not isinstance(d.get('port'), int) or not 1 <= d['port'] <= 65535:
        raise SetupError('Invalid installation state.')
    return d


def version_report(root):
    """Identify what this installation was built from. Reads only local files."""
    d = install_state(root)
    prov = snapshot(root/'setup/SOURCE-PROVENANCE.json')['body']
    commit, fingerprint = 'unknown (installed before version stamping)', 'unknown'
    if prov is not None:
        commit = object_value(json_load(prov), 'Package provenance').get('gateway_commit')
        if not isinstance(commit, str) or not re.fullmatch(r'[0-9a-f]{40}', commit):
            raise SetupError('Package provenance has no valid gateway commit.')
        fingerprint = hashlib.sha256(prov).hexdigest()[:12]
    manifest = snapshot(root/'plugins/agent-model-router/.claude-plugin/plugin.json')['body']
    router = 'unknown'
    if manifest is not None:
        value = object_value(json_load(manifest), 'Router manifest').get('version')
        if isinstance(value, str) and re.fullmatch(r'[0-9A-Za-z.+-]{1,32}', value): router = value
    return ['package commit: ' + commit, 'package fingerprint: ' + fingerprint, 'router plugin: ' + router,
            'codex compatibility version: ' + str(d.get('version', 'unknown'))]


def health_gate(root):
    d = install_state(root); base = 'http://127.0.0.1:%d' % d['port']
    health = get_json(base + '/health')
    ready = get_json(base + '/ready')
    catalog = get_json(base + '/anthropic/v1/models?limit=1000', client_key(root))
    validate_readiness(health, ready, catalog)
    return sorted(m['id'] for m in catalog['data'] if m.get('id', '').startswith('gpt-'))


def verify_manifest(package):
    package = Path(package)
    manifest = object_value(json_load((package/'manifest.json').read_bytes()), 'Manifest')
    files = object_value(manifest.get('files'), 'Manifest files')
    actual = set()
    for p in package.rglob('*'):
        if p.is_symlink(): raise SetupError('Package symlink refused.')
        if p.is_file() and p.name != '.DS_Store':
            name = p.relative_to(package).as_posix()
            if name != 'manifest.json': actual.add(name)
    if actual != set(files): raise SetupError('Package file list differs from manifest.')
    for name, want in files.items():
        if Path(name).is_absolute() or '..' in Path(name).parts:
            raise SetupError('Unsafe manifest path.')
        if hashlib.sha256((package/name).read_bytes()).hexdigest() != want:
            raise SetupError('Package checksum mismatch: ' + name)


def helper_run(root, args):
    result = subprocess.run([str(root/'bin/claude-settings-preimage')] + args,
                            stdin=subprocess.DEVNULL, capture_output=True, timeout=60)
    if result.returncode:
        code = result.stdout.decode(errors='replace').strip()
        allowed = {'settings_writer_active', 'settings_changed', 'preflight_unavailable', 'backup_not_sealed', 'maintenance_busy'}
        raise SetupError('Offline settings helper refused: ' + (code if code in allowed else 'check_failed'))


def prepare_transaction(home, backup, settings_after, instructions_after):
    backup.mkdir(mode=0o700, parents=False, exist_ok=False)
    entries = []
    for name, after in [('settings.json', settings_after), ('CLAUDE.md', instructions_after)]:
        path = home/name; before = snapshot(path)
        for suffix, value in [('before', before['body']), ('after', after)]:
            if value is not None: write_private(backup/(name+'.'+suffix), value)
        entries.append({'name': name, 'before_exists': before['body'] is not None,
                        'before_mode': before['mode'], 'after_sha256': hashlib.sha256(after).hexdigest(),
                        'before_sha256': hashlib.sha256(before['body']).hexdigest() if before['body'] is not None else None})
    write_private(backup/'transaction.json', json.dumps({'format': 1, 'home': str(home), 'entries': entries}, indent=2).encode())
    return entries


def rollback_transaction(backup, home):
    backup = safe_path(str(backup)); home = safe_path(str(home))
    d = object_value(json_load((backup/'transaction.json').read_bytes()), 'Transaction')
    if d.get('format') != 1 or d.get('home') != str(home) or [e.get('name') for e in d.get('entries', [])] != ['settings.json', 'CLAUDE.md']:
        raise SetupError('Invalid settings transaction.')
    changes = []
    # Preflight BOTH files before writing either. New user edits always win.
    for e in d['entries']:
        path = home/e['name']; current = snapshot(path)
        before = snapshot(backup/(e['name']+'.before'))['body'] if e['before_exists'] else None
        if (hashlib.sha256(before).hexdigest() if before is not None else None) != e['before_sha256']:
            raise SetupError('Backup preimage checksum mismatch.')
        current_hash = hashlib.sha256(current['body']).hexdigest() if current['body'] is not None else None
        if current_hash == e['before_sha256']:
            continue
        if current_hash != e['after_sha256']:
            raise SetupError('Settings or instructions changed after install; rollback refused to preserve newer edits.')
        changes.append((path, current, before, e['before_mode'] or 0o600))
    for path, current, before, mode in changes:
        replace_checked(path, current, before, mode)



def finish_restore(root, backup, home):
    """Retire only a fully restored transaction; retain every historical backup."""
    root = safe_path(str(root)); backup = safe_path(str(backup)); home = safe_path(str(home))
    if backup.parent != root/'backups':
        raise SetupError('Restored transaction is outside this installation.')
    record = object_value(json_load((backup/'transaction.json').read_bytes()), 'Transaction')
    for entry in record['entries']:
        current = snapshot(home/entry['name'])
        digest = hashlib.sha256(current['body']).hexdigest() if current['body'] is not None else None
        if digest != entry['before_sha256'] or current['mode'] != entry['before_mode']:
            raise SetupError('Restoration verification failed; active rollback pointer retained.')
    pointer = root/'configure-backup.txt'
    held = snapshot(pointer)
    if held['body'] != (str(backup)+'\n').encode():
        raise SetupError('Rollback pointer changed; refusing to retire it.')
    restored = backup/'restored.json'
    if not restored.exists():
        write_private(restored, json.dumps({'status':'restored','verified_at':time.time()}).encode())
    replace_checked(pointer, held, None)


def configure(root, home, remove_overrides=False):
    root = safe_path(str(root)); home = safe_path(str(home))
    if (root/'configure-backup.txt').exists():
        raise SetupError('An active settings transaction exists. Restore it before configuring again.')
    health_gate(root)
    if os.environ.get('CLAUDE_CONFIG_DIR'):
        raise SetupError('Custom CLAUDE_CONFIG_DIR is not supported by this installer.')
    if not home.exists(): home.mkdir(mode=0o700)
    settings = home/'settings.json'; instructions = home/'CLAUDE.md'
    old_settings = snapshot(settings); old_md = snapshot(instructions)
    existing = {} if old_settings['body'] is None else object_value(json_load(old_settings['body']), 'Settings')
    state = install_state(root)
    merged = merge_settings(existing, client_key(root), state['port'], str(root/'plugins/agent-model-router'), remove_overrides)
    policy = (root/'setup/payload/routing-policy.md').read_text()
    new_md = merge_instructions((old_md['body'] or b'').decode(), policy).encode()
    new_settings = (json.dumps(merged, indent=2) + '\n').encode()
    stamp = time.strftime('%Y%m%d-%H%M%S') + '-' + uuid.uuid4().hex[:12]
    backups = root/'backups'; backups.mkdir(mode=0o700, exist_ok=True)
    offline = backups/('offline-'+stamp)
    helper_run(root, ['capture', '--settings', str(settings), '--backup', str(offline), '--offline'])
    if snapshot(settings) != old_settings or snapshot(instructions) != old_md:
        raise SetupError('Global files changed during preflight; nothing edited.')
    txn = backups/('claude-setup-'+stamp)
    prepare_transaction(home, txn, new_settings, new_md)
    write_private(root/'configure-backup.txt', (str(txn)+'\n').encode())
    try:
        replace_checked(instructions, old_md, new_md)
        replace_checked(settings, old_settings, new_settings)
        helper_run(root, ['seal-current', '--settings', str(settings), '--backup', str(offline), '--offline'])
        helper_run(root, ['verify', '--backup', str(offline)])
        health_gate(root)
    except BaseException:
        # Safe against ordinary exceptions/interrupts. SIGKILL recovery uses the
        # persisted preimages + expected after hashes via rollback-settings.
        rollback_transaction(txn, home)
        finish_restore(root, txn, home)
        raise
    return txn


def restore(root, home):
    root = safe_path(str(root)); install_state(root)
    path = safe_path((root/'configure-backup.txt').read_text().strip())
    if path.parent != root/'backups': raise SetupError('Backup pointer outside installation.')
    check = root/'backups'/('offline-rollback-'+time.strftime('%Y%m%d-%H%M%S')+'-'+uuid.uuid4().hex[:12])
    helper_run(root, ['capture', '--settings', str(home/'settings.json'), '--backup', str(check), '--offline'])
    rollback_transaction(path, home)
    helper_run(root, ['abandon-capture', '--backup', str(check)])
    finish_restore(root, path, home)
    return path


def init_root(root, port, user, device, version):
    root = safe_path(str(root))
    if root.exists(): raise SetupError('Install root exists. Fresh installs only; choose a new root or follow recovery instructions.')
    if not root.parent.is_dir(): raise SetupError('Install root parent must already exist.')
    if not 1024 <= port <= 65535: raise SetupError('Choose a nonprivileged port from 1024 to 65535.')
    if not re.fullmatch(r'\d{1,3}\.\d{1,3}\.\d{1,3}', version): raise SetupError('Client version must be X.Y.Z.')
    for value in (user, device):
        if not re.fullmatch(r'[A-Za-z0-9_.-]{1,64}', value): raise SetupError('Labels need 1..64 letters, digits, dots, underscores or hyphens.')
    home = Path.home()
    if root in [home, home/'.claude', home/'.codex'] or root in home.parents: raise SetupError('Unsafe installation root.')
    with socket.socket() as sock:
        try: sock.bind(('127.0.0.1', port))
        except OSError: raise SetupError('Port occupied; stop the known owner yourself or choose another port.') from None
    label = 'local.codex-proxy.gateway'
    plist = home/'Library/LaunchAgents'/(label+'.plist')
    if plist.exists() or plist.is_symlink(): raise SetupError('A gateway LaunchAgent already exists; use existing installation instead.')
    loaded = subprocess.run(['launchctl', 'print', 'gui/%d/%s' % (os.getuid(), label)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
    if loaded.returncode == 0: raise SetupError('A loaded gateway service already exists; refusing to replace it.')
    plugin_dirs = json_load((home/'.claude/settings.json').read_bytes()).get('env', {}).get('CLAUDE_CODE_PLUGIN_DIRS', '') if (home/'.claude/settings.json').exists() else ''
    if 'agent-model-router' in plugin_dirs: raise SetupError('A router is already configured; manual migration required.')
    root.mkdir(mode=0o700)
    for d in ['bin', 'data', 'backups', 'plugins', 'auth', 'logs']: (root/d).mkdir(mode=0o700)
    write_private(root/'installation.json', json.dumps({'format':1,'root':str(root),'port':port,'user':user,'device':device,'version':version,'label':label},indent=2).encode())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['verify-package','init','key-check','health','models','configure','restore','config','version'])
    parser.add_argument('path'); parser.add_argument('--port',type=int,default=10001)
    parser.add_argument('--user',default='local');parser.add_argument('--device',default='mac')
    parser.add_argument('--version',default='0.164.0');parser.add_argument('--remove-overrides',action='store_true')
    args=parser.parse_args(); root=Path(args.path)
    if args.action=='verify-package': verify_manifest(root); print('Package checksums verified.')
    elif args.action=='version':print('\n'.join(version_report(root)))
    elif args.action=='init':init_root(root,args.port,args.user,args.device,args.version)
    elif args.action=='key-check':client_key(root);print('Private client key captured.')
    elif args.action in ['health','models']:
        ids=health_gate(root)
        print('\n'.join(ids) if args.action=='models' else 'Health, readiness, both providers and required model aliases verified (no inference).')
    elif args.action=='configure': print('Configured; private rollback backup:',configure(root,Path.home()/'.claude',args.remove_overrides))
    elif args.action=='restore': print('Settings restored; gateway remains running. Backup:',restore(root,Path.home()/'.claude'))
    elif args.action=='config':
        s=(root/'source/config.yaml').read_text();d=install_state(root)
        if s.count('\nsettings:\n')!=1:raise SetupError('Unexpected source config shape.')
        write_private(root/'config.yaml',s.replace('\nsettings:\n','\nsettings:\n  codex_client_version: "'+d['version']+'"\n',1).encode())

if __name__=='__main__':
    try:main()
    except KeyboardInterrupt:sys.exit('Setup interrupted. Use local recovery commands; no token values printed.')
    except Exception as error:
        # Never emit arbitrary exception text: an HTTP body or JSON error may contain secrets.
        message=str(error) if isinstance(error,SetupError) else type(error).__name__+' (details withheld; inspect local files safely)'
        sys.exit('ERROR: '+message)
