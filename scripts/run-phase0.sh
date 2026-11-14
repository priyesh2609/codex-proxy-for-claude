#!/bin/bash
set -euo pipefail

bound_scanner() {
  python3 -I -S - "$@" <<'PY'
import hashlib, json, os, re, stat, sys
try:
    repo, stage, compat = sys.argv[1:]
    def physical(path):
        if not path.startswith('/') or os.path.normpath(path) != path or os.path.realpath(path) != path:
            raise ValueError()
        if path == '/tmp' or path == '/var' or path.startswith(('/tmp/', '/var/')):
            raise ValueError()
    def identity(path, directory, mode):
        physical(path)
        value = os.lstat(path)
        if value.st_uid != os.geteuid() or (stat.S_ISDIR(value.st_mode) if directory else stat.S_ISREG(value.st_mode)) is not True:
            raise ValueError()
        if mode and stat.S_IMODE(value.st_mode) != mode or not directory and value.st_nlink != 1:
            raise ValueError()
        return {'device':value.st_dev, 'inode':value.st_ino, 'mode':value.st_mode, 'owner':value.st_uid}
    physical(repo)
    physical(stage)
    if compat:
        physical(compat)
        if not stat.S_ISDIR(os.lstat(compat).st_mode): raise ValueError()
    if not re.fullmatch(r'/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}', stage): raise ValueError()
    suffix = stage[-6:]
    directory = '/private/tmp/codex-proxy-phase0-scanner.' + suffix
    binary = directory + '/secret-scan'
    scanner_id = identity(directory, True, 0o700)
    if sorted(os.listdir(directory)) != ['binding.json', 'secret-scan']: raise ValueError()
    binary_id = identity(binary, False, 0o700)
    binding_path = directory + '/binding.json'
    binding_id = identity(binding_path, False, 0o600)
    fd = os.open(binding_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        opened = os.fstat(fd)
        if (opened.st_dev, opened.st_ino) != (binding_id['device'], binding_id['inode']): raise ValueError()
        binding = os.read(fd, 8193)
        if len(binding) > 8192 or os.read(fd, 1): raise ValueError()
    finally: os.close(fd)
    fd = os.open(binary, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        opened = os.fstat(fd)
        if (opened.st_dev, opened.st_ino) != (binary_id['device'], binary_id['inode']) or not 0 < opened.st_size <= 256*1024*1024: raise ValueError()
        digest = hashlib.sha256()
        total = 0
        while True:
            part = os.read(fd, 1024*1024)
            if not part: break
            total += len(part)
            if total > 256*1024*1024: raise ValueError()
            digest.update(part)
        after = os.fstat(fd)
        if total != opened.st_size or (after.st_size,after.st_mtime_ns) != (opened.st_size,opened.st_mtime_ns): raise ValueError()
    finally: os.close(fd)
    saved = json.loads(binding)
    def phase_identity(mode):
        path='/private/tmp/codex-proxy-phase0-'+mode+'.'+suffix
        if os.path.lexists(path): return identity(path,True,0o700)
        value=saved[mode+'_identity']
        if set(value)!={'device','inode','mode','owner'}: raise ValueError()
        if value!={'device':0,'inode':0,'mode':0,'owner':0} and (value['mode']!=stat.S_IFDIR|0o700 or value['owner']!=os.geteuid() or value['inode']<=0): raise ValueError()
        return value
    guardian={'active':'0','euid':'0000000000','kernel_birth':'00000000000000000000:00000000000000000000','pgid':'0000000000','pid':'0000000000'}
    expected = {'binary':binary_id, 'binary_sha256':digest.hexdigest(), 'binding_identity':binding_id,
                'guardian':guardian,'native_identity':phase_identity('native'),'pro_identity':phase_identity('pro'),'repo':repo,
                'repo_identity':identity(repo,True,0), 'scanner_identity':scanner_id, 'schema':'codex-proxy/phase0-scanner-binding/v1',
                'stage':stage, 'stage_identity':identity(stage,True,0o700), 'suffix':suffix}
    canonical = json.dumps(expected, ensure_ascii=False, separators=(',',':'))
    for original, escaped in (('<','\\u003c'),('>','\\u003e'),('&','\\u0026'),('\u2028','\\u2028'),('\u2029','\\u2029')):
        canonical = canonical.replace(original,escaped)
    if (canonical+'\n').encode() != binding: raise ValueError()
    if identity(binary,False,0o700) != binary_id or identity(binding_path,False,0o600) != binding_id: raise ValueError()
    print(binary)
except BaseException:
    sys.exit(1)
PY
}

phase0_scan() {
  local scan_repo='' scan_stage='' scan_compat='' scan_bin scan_result scan_status
  while (( $# )); do
    [[ $# -ge 2 ]] || { printf '%s\n' invalid_input; return 1; }
    case "$1" in
      --repo) [[ -z "$scan_repo" ]] || { printf '%s\n' invalid_input; return 1; }; scan_repo=$2 ;;
      --stage) [[ -z "$scan_stage" ]] || { printf '%s\n' invalid_input; return 1; }; scan_stage=$2 ;;
      --compat) [[ -z "$scan_compat" ]] || { printf '%s\n' invalid_input; return 1; }; scan_compat=$2 ;;
      *) printf '%s\n' invalid_input; return 1 ;;
    esac
    shift 2
  done
  [[ -n "$scan_repo" && -n "$scan_stage" ]] || { printf '%s\n' invalid_input; return 1; }
  if ! scan_bin="$(bound_scanner "$scan_repo" "$scan_stage" "$scan_compat" 2>/dev/null)"; then
    printf '%s\n' invalid_input; return 1
  fi
  local scan_args=(scan --repo "$scan_repo" --stage "$scan_stage")
  [[ -z "$scan_compat" ]] || scan_args+=(--compat "$scan_compat")
  scan_status=0
  scan_result="$(/usr/bin/env -i GOTRACEBACK=none "$scan_bin" "${scan_args[@]}" 2>/dev/null)" || scan_status=$?
  if [[ "$scan_result" == clean && "$scan_status" -eq 0 ]]; then
    printf '%s\n' clean; return 0
  fi
  case "$scan_result" in
    detected|invalid_input|io_failure|canceled|internal_failure) printf '%s\n' "$scan_result" ;;
    *) printf '%s\n' internal_failure ;;
  esac
  return 1
}

# The scan arm cannot enter a compiler, test runner, or capture bootstrap.
capture_supervisor() {
  local source_root
  source_root="$(cd -- "${BASH_SOURCE[0]%/*}/.." && pwd -P)"
  exec python3 -I -S - "$source_root" "$@" <<'PY'
# BEGIN PRIVATE CAPTURE SUPERVISOR
import ctypes, errno, fcntl, hashlib, ipaddress, json, os, re, selectors, signal, socket, stat, subprocess, sys, time

class Rejected(Exception):
    pass

class RecoveryRequired(Rejected):
    pass

def inactive_guardian():
    return {'active':'0','euid':'0000000000','kernel_birth':'00000000000000000000:00000000000000000000','pgid':'0000000000','pid':'0000000000'}

class GuardianBinding:
    def __init__(self,repo,stage,binary):
        if not re.fullmatch(r'/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}',stage): raise Rejected()
        self.repo,self.stage,self.binary=repo,stage,binary
        self.suffix=stage[-6:]
        self.directory='/private/tmp/codex-proxy-phase0-scanner.'+self.suffix
        if binary!=self.directory+'/secret-scan': raise Rejected()
        self.path=self.directory+'/binding.json'
        self.fd=os.open(self.path,os.O_RDWR|os.O_NOFOLLOW|os.O_NONBLOCK)
        self.identity=self.file_identity(self.path,False,0o600)
        self.data=os.pread(self.fd,8193,0)
        try: self.validate()
        except BaseException:
            os.close(self.fd);self.fd=None
            raise
    @staticmethod
    def canonical(value):
        text=json.dumps(value,ensure_ascii=False,separators=(',',':'),sort_keys=True)
        for original,escaped in (('<','\\u003c'),('>','\\u003e'),('&','\\u0026'),('\u2028','\\u2028'),('\u2029','\\u2029')): text=text.replace(original,escaped)
        return (text+'\n').encode()
    @staticmethod
    def file_identity(path,directory,mode):
        if not os.path.isabs(path) or os.path.normpath(path)!=path or os.path.realpath(path)!=path: raise Rejected()
        value=os.lstat(path)
        if value.st_uid!=os.geteuid() or (stat.S_ISDIR(value.st_mode) if directory else stat.S_ISREG(value.st_mode)) is not True: raise Rejected()
        if mode and stat.S_IMODE(value.st_mode)!=mode or not directory and value.st_nlink!=1: raise Rejected()
        return {'device':value.st_dev,'inode':value.st_ino,'mode':value.st_mode,'owner':value.st_uid}
    def validate(self):
        if not 0<len(self.data)<=8192 or os.pread(self.fd,8193,0)!=self.data or self.file_identity(self.path,False,0o600)!=self.identity: raise Rejected()
        held=os.fstat(self.fd)
        if (held.st_dev,held.st_ino)!=(self.identity['device'],self.identity['inode']) or held.st_size!=len(self.data): raise Rejected()
        value=json.loads(self.data)
        if set(value)!={'binary','binary_sha256','binding_identity','guardian','native_identity','pro_identity','repo','repo_identity','scanner_identity','schema','stage','stage_identity','suffix'}: raise Rejected()
        guardian=value['guardian']
        if set(guardian)!=set(inactive_guardian()) or any(not isinstance(v,str) for v in guardian.values()): raise Rejected()
        if guardian!=inactive_guardian():
            if guardian['active']!='1' or any(not re.fullmatch(r'[0-9]{10}',guardian[k]) for k in ('pid','pgid','euid')) or not re.fullmatch(r'[0-9]{20}:[0-9]{20}',guardian['kernel_birth']): raise Rejected()
            if int(guardian['pid'])<=1 or guardian['pid']!=guardian['pgid'] or int(guardian['euid'])!=os.geteuid() or int(guardian['kernel_birth'][:20])<=0: raise Rejected()
        expected=dict(value)
        expected.update(repo=self.repo,stage=self.stage,suffix=self.suffix,schema='codex-proxy/phase0-scanner-binding/v1',binding_identity=self.identity,
                        binary=self.file_identity(self.binary,False,0o700),repo_identity=self.file_identity(self.repo,True,0),
                        scanner_identity=self.file_identity(self.directory,True,0o700),stage_identity=self.file_identity(self.stage,True,0o700))
        if sorted(os.listdir(self.directory))!=['binding.json','secret-scan']: raise Rejected()
        fd=os.open(self.binary,os.O_RDONLY|os.O_NOFOLLOW)
        try:
            info=os.fstat(fd)
            if (info.st_dev,info.st_ino)!=(expected['binary']['device'],expected['binary']['inode']) or not 0<info.st_size<=256*1024*1024: raise Rejected()
            digest=hashlib.sha256()
            while True:
                chunk=os.read(fd,1024*1024)
                if not chunk: break
                digest.update(chunk)
            expected['binary_sha256']=digest.hexdigest()
        finally: os.close(fd)
        for mode in ('native','pro'):
            path='/private/tmp/codex-proxy-phase0-'+mode+'.'+self.suffix
            if os.path.lexists(path): expected[mode+'_identity']=self.file_identity(path,True,0o700)
            else:
                identity=value[mode+'_identity']
                if set(identity)!={'device','inode','mode','owner'} or identity['mode']!=stat.S_IFDIR|0o700 or identity['owner']!=os.geteuid() or identity['inode']<=0: raise Rejected()
        if self.canonical(expected)!=self.data: raise Rejected()
        return value
    def write_guardian(self,guardian):
        value=self.validate()
        value['guardian']=guardian
        updated=self.canonical(value)
        if len(updated)!=len(self.data): raise Rejected()
        if os.pwrite(self.fd,updated,0)!=len(updated): raise RecoveryRequired()
        os.fsync(self.fd)
        self.data=updated
        self.validate()
    def activate(self,value):
        if self.validate()['guardian']!=inactive_guardian(): raise RecoveryRequired()
        self.write_guardian({'active':'1','euid':str(value[1]).zfill(10),'kernel_birth':str(value[4]).zfill(20)+':'+str(value[5]).zfill(20),'pgid':str(value[2]).zfill(10),'pid':str(value[0]).zfill(10)})
    def clear(self): self.write_guardian(inactive_guardian())
    def recover_guardian(self):
        guardian=self.validate()['guardian']
        if guardian==inactive_guardian(): return
        pid=int(guardian['pid'])
        expected=(pid,int(guardian['euid']),int(guardian['pgid']),int(guardian['kernel_birth'][:20]),int(guardian['kernel_birth'][21:]))
        if stable_birth(birth(pid))!=expected: raise RecoveryRequired()
        group_members(pid)
        self.validate()
        if stable_birth(birth(pid))!=expected: raise RecoveryRequired()
        os.killpg(pid,signal.SIGTERM)
        deadline=time.monotonic()+3
        while group_members(pid):
            if time.monotonic()>=deadline: raise RecoveryRequired()
            # A disappearing leader with remaining children is uncertain; never
            # authorize a second signal from a stale PID/group number.
            if stable_birth(birth(pid))!=expected: raise RecoveryRequired()
            time.sleep(0.01)
        self.clear()
    def close(self):
        if self.fd is not None: os.close(self.fd);self.fd=None

class OwnedDirectory:
    def __init__(self,path):
        if not os.path.isabs(path) or os.path.normpath(path)!=path or os.path.realpath(path)!=path: raise Rejected()
        self.path = path
        self.fd = os.open(path,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
        self.identity = self.fingerprint(os.fstat(self.fd))
        self.removed = False
        self.check()
    @staticmethod
    def fingerprint(value):
        if not stat.S_ISDIR(value.st_mode) or value.st_uid!=os.geteuid() or stat.S_IMODE(value.st_mode)!=0o700: raise Rejected()
        return (value.st_dev,value.st_ino,value.st_uid,value.st_mode)
    @classmethod
    def create(cls,path):
        os.mkdir(path,0o700)
        return cls(path)
    def check(self):
        if self.removed or self.fingerprint(os.lstat(self.path))!=self.identity or self.fingerprint(os.fstat(self.fd))!=self.identity: raise Rejected()
    def unlinked(self):
        # A removed directory reports st_nlink 0 on Linux but 2 on macOS APFS;
        # on both, no entry can be created in it. A rename-away still accepts
        # the probe, which is then removed and the caller fails closed.
        if os.fstat(self.fd).st_nlink == 0: return True
        probe = '.phase0-unlinked-probe'
        try: os.mkdir(probe,0o700,dir_fd=self.fd)
        except FileNotFoundError: return True
        except FileExistsError: return False
        os.rmdir(probe,dir_fd=self.fd)
        return False
    def remove(self):
        if self.removed: return
        try: os.lstat(self.path)
        except FileNotFoundError:
            if not self.unlinked(): raise Rejected()
            self.removed=True
            return
        self.check()
        count = [0]
        def empty(fd,depth):
            if depth>64: raise Rejected()
            # Invalidate install authority before deleting any other owned file.
            try: os.unlink('stage.json',dir_fd=fd)
            except FileNotFoundError: pass
            with os.scandir(fd) as entries:
                for entry in entries:
                    count[0] += 1
                    if count[0]>32768: raise Rejected()
                    value = os.stat(entry.name,dir_fd=fd,follow_symlinks=False)
                    if stat.S_ISDIR(value.st_mode):
                        child = os.open(entry.name,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW,dir_fd=fd)
                        try:
                            held = os.fstat(child)
                            if (held.st_dev,held.st_ino)!=(value.st_dev,value.st_ino): raise Rejected()
                            empty(child,depth+1)
                        finally: os.close(child)
                        os.rmdir(entry.name,dir_fd=fd)
                    else: os.unlink(entry.name,dir_fd=fd)
            os.fsync(fd)
        empty(self.fd,0)
        self.check()
        parent = os.open(os.path.dirname(self.path),os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
        try:
            os.rmdir(os.path.basename(self.path),dir_fd=parent)
            os.fsync(parent)
        finally: os.close(parent)
        self.removed = True
    def close(self):
        if self.fd is not None:
            os.close(self.fd)
            self.fd = None

def remove_owned_journal(scanner_path):
    # The R24 journal is a sibling file this exact run's PrepareScannerLifecycle
    # created (its suffix is locally random and never leaked before this
    # point), removed only alongside the owned scanner directory it describes.
    # This never runs for a retained (published-for-later-discard) scanner.
    suffix = scanner_path[-6:]
    for path in ('/private/tmp/codex-proxy-phase0-lifecycle.'+suffix, '/private/tmp/codex-proxy-phase0-lifecycle.'+suffix+'.pending'):
        try: value = os.lstat(path)
        except FileNotFoundError: continue
        if value.st_uid!=os.geteuid() or not stat.S_ISREG(value.st_mode) or value.st_nlink!=1: raise Rejected()
        os.unlink(path)

def birth(pid):
    if not isinstance(pid, int) or pid <= 1: raise Rejected()
    if sys.platform == 'darwin':
        class BSDInfo(ctypes.Structure):
            _fields_ = [('before',ctypes.c_uint32*12), ('comm',ctypes.c_char*16),
                        ('name',ctypes.c_char*32), ('after',ctypes.c_uint32*6),
                        ('seconds',ctypes.c_uint64), ('micros',ctypes.c_uint64)]
        value = BSDInfo()
        library = ctypes.CDLL('/usr/lib/libproc.dylib', use_errno=True)
        n = library.proc_pidinfo(pid,3,0,ctypes.byref(value),ctypes.sizeof(value))
        if n == 0: return None
        if n != ctypes.sizeof(value) or value.before[3] != pid: raise Rejected()
        return (pid,int(value.before[5]),int(value.after[1]),int(value.before[4]),int(value.seconds),int(value.micros))
    if sys.platform.startswith('linux'):
        try:
            path = '/proc/' + str(pid)
            owner = os.stat(path).st_uid
            with open(path+'/stat','rb') as source: raw = source.read(4097)
            if len(raw)>4096: raise Rejected()
            fields = raw[raw.rfind(b')')+2:].split()
            return (pid,owner,int(fields[2]),int(fields[1]),int(fields[19]),0)
        except FileNotFoundError: return None
    raise Rejected()

def group_members(pgid):
    if sys.platform == 'darwin':
        values = (ctypes.c_int*4096)()
        n = ctypes.CDLL('/usr/lib/libproc.dylib').proc_listpids(2,pgid,values,ctypes.sizeof(values))
        if n < 0 or n >= ctypes.sizeof(values) or n % ctypes.sizeof(ctypes.c_int): raise Rejected()
        pids = list(values)[:n//ctypes.sizeof(ctypes.c_int)]
    elif sys.platform.startswith('linux'):
        pids = [int(name) for name in os.listdir('/proc') if name.isdecimal()]
        if len(pids)>32768: raise Rejected()
    else: raise Rejected()
    result = []
    for pid in pids:
        if pid <= 1: continue
        value = birth(pid)
        if value is not None and value[2] == pgid:
            if value[1] != os.geteuid(): raise Rejected()
            result.append(value)
    return result

def stable_birth(value):
    # Reparenting after controller death changes PPID, not process identity.
    return None if value is None else value[:3]+value[4:]

class Supervisor:
    def __init__(self, controller, binding=None):
        self.controller = controller
        self.binding = binding
        self.records = {}
        self.seen = set()
    def register(self, pid):
        if pid in self.seen or len(self.seen)>=16: raise Rejected()
        value = birth(pid)
        if value is None or value[1] != os.geteuid() or value[2] != pid or value[3] != self.controller: raise Rejected()
        self.records[pid] = stable_birth(value)
        self.seen.add(pid)
        if self.binding is not None: self.binding.activate(value)
    def validate(self, pid):
        if pid not in self.records or stable_birth(birth(pid)) != self.records[pid]: raise Rejected()
    def close(self, pid):
        self.validate(pid)
        for signum, limit in ((signal.SIGTERM,0.5),(signal.SIGKILL,2.0)):
            deadline = time.monotonic()+limit
            while True:
                self.validate(pid)
                members = [value for value in group_members(pid) if value[0] != pid]
                if not members: return
                for value in members:
                    if birth(value[0]) != value: raise Rejected()
                    try: os.kill(value[0],signum)
                    except ProcessLookupError: pass
                if time.monotonic()>=deadline: break
                time.sleep(0.01)
        raise Rejected()
    def abort(self, pid):
        self.validate(pid)
        group_members(pid)
        self.validate(pid)
        try: os.killpg(pid,signal.SIGKILL)
        except ProcessLookupError: pass
    def done(self, pid):
        if pid not in self.records or group_members(pid): raise Rejected()
        if self.binding is not None: self.binding.clear()
        del self.records[pid]
    def request(self, record):
        match = re.fullmatch(rb'(register|close|done|abort) ([1-9][0-9]{0,9})\n',record)
        if match is None: raise Rejected()
        getattr(self,match[1].decode('ascii'))(int(match[2]))

def run_controller(executable,arguments,owned,timeout,binding=None):
    for directory in owned: directory.check()
    handshake_r, handshake_w = os.pipe()
    event_r,event_w = os.pipe()
    ack_r,ack_w = os.pipe()
    output_r,output_w = os.pipe()
    null = os.open('/dev/null',os.O_RDWR)
    descriptors = [handshake_r,handshake_w,event_r,event_w,ack_r,ack_w,output_r,output_w,null]
    child = None
    selector = selectors.DefaultSelector()
    handlers = {}
    interrupted = [False]
    wrapper_parent = os.getppid()
    supervisor = None
    waited = False
    controller_identity = None
    try:
        os.write(handshake_w,os.urandom(16).hex().encode()+b'\n'+owned[2].path.encode()+b'\n')
        os.close(handshake_w); descriptors.remove(handshake_w)
        for signum in (signal.SIGTERM,signal.SIGINT,signal.SIGHUP):
            handlers[signum] = signal.signal(signum,lambda *_: interrupted.__setitem__(0,True))
        child = os.fork()
        if child == 0:
            try:
                os.setsid()
                sources = [(0,null),(1,output_w),(2,null),(4,handshake_r),
                           (5,owned[0].fd),(6,owned[1].fd),(7,owned[2].fd),(8,event_w),(9,ack_r)]
                copies = [(dest,fcntl.fcntl(source,fcntl.F_DUPFD_CLOEXEC,20)) for dest,source in sources]
                for dest,source in copies: os.dup2(source,dest,inheritable=True)
                try: os.close(3)
                except OSError: pass
                os.closerange(10,1048576)
                environment = {key:value for key,value in os.environ.items() if key in ('HOME','PATH','USER','LOGNAME','SHELL','TMPDIR','TERM','LANG','LC_ALL','LC_CTYPE')}
                environment['GOTRACEBACK']='none'
                os.execve(executable,[executable]+arguments,environment)
            except BaseException: os._exit(1)
        for fd in (handshake_r,event_w,ack_r,output_w,null):
            os.close(fd); descriptors.remove(fd)
        controller_identity = birth(child)
        supervisor = Supervisor(child,binding)
        for fd in (event_r,output_r):
            os.set_blocking(fd,False)
            selector.register(fd,selectors.EVENT_READ)
        request,output = bytearray(),bytearray()
        deadline = time.monotonic()+timeout
        status = None
        while True:
            if interrupted[0] or os.getppid()!=wrapper_parent or time.monotonic()>=deadline: raise Rejected()
            for key,_ in selector.select(0.05):
                part = os.read(key.fd,128)
                if not part:
                    selector.unregister(key.fd)
                    continue
                if key.fd==output_r:
                    output.extend(part)
                    if len(output)>32: raise Rejected()
                else:
                    request.extend(part)
                    if len(request)>64: raise Rejected()
                    while b'\n' in request:
                        end = request.index(10)+1
                        supervisor.request(bytes(request[:end]))
                        del request[:end]
                        os.write(ack_w,b'ok\n')
            pid,status = os.waitpid(child,os.WNOHANG)
            if pid:
                waited = True
                # Drain only bounded closed controller output after it exits.
                while len(output)<=32:
                    try: part = os.read(output_r,33-len(output))
                    except BlockingIOError: break
                    if not part: break
                    output.extend(part)
                if status!=0 or request or supervisor.records or bytes(output)!=b'unchanged\n': raise Rejected()
                return 'unchanged'
    except BaseException:
        return 'unknown'
    finally:
        # The controller gets a graceful bounded opportunity to verify its held
        # source, zero buffers, and close/reap its PTY guardian before forced stop.
        if child and not waited:
            value = birth(child)
            if value is not None and value==controller_identity:
                try: os.kill(child,signal.SIGTERM)
                except ProcessLookupError: pass
                until = time.monotonic()+1
                while time.monotonic()<until:
                    pid,_ = os.waitpid(child,os.WNOHANG)
                    if pid: waited=True; break
                    time.sleep(0.01)
                if not waited and birth(child)==controller_identity:
                    try: os.kill(child,signal.SIGKILL)
                    except ProcessLookupError: pass
            if not waited:
                os.waitpid(child,0)
                waited=True
        # No PID-only signal is ever authorized. A leaderless nonempty group
        # cannot be recovered safely and remains a closed recovery failure.
        if supervisor is not None:
            for pid in list(supervisor.records):
                try:
                    if stable_birth(birth(pid))==supervisor.records[pid]: supervisor.abort(pid)
                    until=time.monotonic()+3
                    while group_members(pid) and time.monotonic()<until: time.sleep(0.01)
                    supervisor.done(pid)
                except BaseException: pass
        selector.close()
        for fd in descriptors:
            try: os.close(fd)
            except OSError: pass
        for signum,handler in handlers.items(): signal.signal(signum,handler)
        if supervisor is not None and supervisor.records:
            # This contains only closed nonsecret process metadata. The caller
            # retains an empty noninstallable stage rather than claiming cleanup.
            raise RecoveryRequired()

def capture_main(arguments):
    scanner = None
    build = None
    owned = []
    retained = False
    started = False
    binding = None
    recovery = False
    handlers={}
    def interrupted(*unused): raise Rejected()
    try:
        for signum in (signal.SIGTERM,signal.SIGINT,signal.SIGHUP):
            handlers[signum]=signal.signal(signum,interrupted)
        values={}
        while arguments and arguments[0]!='--':
            if len(arguments)<2 or arguments[0] not in ('--listen','--timeout','--pro-auth-file') or arguments[0] in values: raise Rejected()
            values[arguments[0]]=arguments[1]
            arguments=arguments[2:]
        if arguments!=['--','claude'] or set(values)!={'--listen','--timeout','--pro-auth-file'}: raise Rejected()
        address=values['--listen']
        if address.startswith('['):
            host,port=address[1:].split(']:')
        else: host,port=address.rsplit(':',1)
        ip=ipaddress.ip_address(host)
        if not ip.is_loopback or not port.isdecimal() or not 0<int(port)<=65535 or int(port)==10001: raise Rejected()
        duration=re.fullmatch(r'([1-9][0-9]*)(s|m)',values['--timeout'])
        if duration is None: raise Rejected()
        timeout=int(duration[1])*(60 if duration[2]=='m' else 1)
        if timeout>1800: raise Rejected()
        auth=values['--pro-auth-file']
        if not os.path.isabs(auth) or os.path.normpath(auth)!=auth or '\n' in auth or '\r' in auth: raise Rejected()
        # The shell/controller wrapper never opens, hashes, copies, or stats auth.
        with socket.socket(socket.AF_INET6 if ip.version==6 else socket.AF_INET) as listener:
            listener.bind((host,int(port)))
        repo=os.getcwd()
        if os.path.realpath(repo)!=repo: raise Rejected()
        def command(args,scanner_input=False):
            environment={'GOTRACEBACK':'none'} if scanner_input else {**os.environ,'GOTRACEBACK':'none'}
            result=subprocess.run(args,cwd=repo,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=120,env=environment)
            if result.returncode or len(result.stdout)>8192: raise Rejected()
            return result.stdout
        if command(['git','rev-parse','--show-toplevel'])!=repo.encode()+b'\n': raise Rejected()
        if command(['git','status','--porcelain','--','internal/transition/compatibility']): raise Rejected()
        suffix=os.urandom(3).hex()
        scanner_path='/private/tmp/codex-proxy-phase0-scanner.'+suffix
        scanner=OwnedDirectory.create(scanner_path)
        build=OwnedDirectory.create('/private/tmp/codex-proxy-phase0-build.'+suffix)
        binary=scanner_path+'/secret-scan'
        controller=build.path+'/phase0-capture'
        # Compilation and executable verification precede stage creation/auth.
        command(['go','build','-o',binary,'./cmd/secret-scan'])
        command(['go','build','-o',controller,'./cmd/phase0-capture'])
        for path in (binary,controller):
            os.chmod(path,0o700)
            fd=os.open(path,os.O_RDONLY|os.O_NOFOLLOW)
            try:
                info=os.fstat(fd)
                if not stat.S_ISREG(info.st_mode) or info.st_uid!=os.geteuid() or info.st_nlink!=1 or stat.S_IMODE(info.st_mode)!=0o700 or not 0<info.st_size<=256*1024*1024: raise Rejected()
                digest=hashlib.file_digest(os.fdopen(os.dup(fd),'rb'),'sha256').digest()
                os.lseek(fd,0,0)
                if hashlib.file_digest(os.fdopen(os.dup(fd),'rb'),'sha256').digest()!=digest: raise Rejected()
            finally: os.close(fd)
        stage=OwnedDirectory.create('/private/tmp/codex-proxy-phase0.'+suffix)
        owned.append(stage)
        native=OwnedDirectory.create('/private/tmp/codex-proxy-phase0-native.'+suffix)
        owned.append(native)
        pro=OwnedDirectory.create('/private/tmp/codex-proxy-phase0-pro.'+suffix)
        owned.append(pro)
        if command([controller,'probe-scanner-bind','--repo',repo,'--stage',stage.path,'--binary',binary])!=b'bound\n': raise Rejected()
        binding=GuardianBinding(repo,stage.path,binary)
        started=True
        args=['probe-run','--listen',address,'--timeout',values['--timeout'],'--pro-auth-file',auth,'--stage',stage.path,'--','claude']
        if run_controller(controller,args,[native,pro,stage],timeout+15,binding)!='unchanged': raise Rejected()
        native.remove(); pro.remove()
        # Only closed artifacts survive here. A scan failure retains them and
        # their bound executable for a later-shell recovery, never raw output.
        retained=True
        if command([binary,'scan','--repo',repo,'--stage',stage.path],scanner_input=True)!=b'clean\n': raise Rejected()
        if command([controller,'legacy-compat','--verify','--stage',stage.path])!=b'':
            # The lifecycle verifier is authoritative; its human summary is
            # never included in capture stdout.
            pass
        stage.check()
        build.remove()
        print(stage.path)
        return 0
    except RecoveryRequired:
        retained=True
        recovery=True
        print('manual_recovery_required')
        return 1
    except BaseException:
        print('phase0_probe_rejected' if started else 'invalid_input')
        return 1
    finally:
        if binding is not None: binding.close()
        for directory in reversed(owned):
            try:
                if not recovery and (not retained or directory is not owned[0]): directory.remove()
            except BaseException: pass
            directory.close()
        if build is not None:
            try: build.remove()
            except BaseException: pass
            build.close()
        if scanner is not None:
            try:
                if not retained:
                    scanner.remove()
                    remove_owned_journal(scanner.path)
            except BaseException: pass
            scanner.close()
        for signum,handler in handlers.items(): signal.signal(signum,handler)

def recover_main(arguments):
    binding=None
    held=[]
    handlers={}
    def interrupted(*unused): raise RecoveryRequired()
    try:
        for signum in (signal.SIGTERM,signal.SIGINT,signal.SIGHUP): handlers[signum]=signal.signal(signum,interrupted)
        if len(arguments)!=2 or arguments[0]!='--stage': raise RecoveryRequired()
        stage=arguments[1]
        if not re.fullmatch(r'/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}',stage): raise RecoveryRequired()
        repo=os.getcwd()
        binary='/private/tmp/codex-proxy-phase0-scanner.'+stage[-6:]+'/secret-scan'
        binding=GuardianBinding(repo,stage,binary)
        value=binding.validate()
        # Recovery is only for an interrupted, noninstallable capture. A stage
        # with any published artifact belongs to Task1 discard/finalize instead.
        stage_dir=OwnedDirectory(stage);held.append(stage_dir)
        if os.listdir(stage_dir.fd): raise RecoveryRequired()
        phases=[]
        for mode in ('native','pro'):
            path='/private/tmp/codex-proxy-phase0-'+mode+'.'+stage[-6:]
            if os.path.lexists(path):
                directory=OwnedDirectory(path);held.append(directory);phases.append(directory)
                if GuardianBinding.file_identity(path,True,0o700)!=value[mode+'_identity']: raise RecoveryRequired()
        scanner=OwnedDirectory(binding.directory);held.append(scanner)
        binding.recover_guardian()
        binding.validate()
        for directory in phases: directory.remove()
        # Raw owned phase data is gone; only the bound prebuilt scanner can scan
        # repository/stage bytes, with a closed environment and no compiler.
        result=subprocess.run([binary,'scan','--repo',repo,'--stage',stage],stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=120,env={'GOTRACEBACK':'none'})
        if result.returncode or result.stdout!=b'clean\n': raise RecoveryRequired()
        binding.validate()
        if os.listdir(stage_dir.fd): raise RecoveryRequired()
        stage_dir.remove()
        binding.close();binding=None
        scanner.remove()
        remove_owned_journal(scanner.path)
        print('verified')
        return 0
    except BaseException:
        print('manual_recovery_required')
        return 1
    finally:
        if binding is not None: binding.close()
        for directory in held: directory.close()
        for signum,handler in handlers.items(): signal.signal(signum,handler)

def lifecycle_main(arguments,source_root):
    build=None
    handlers={}
    def interrupted(*unused): raise Rejected()
    try:
        for signum in (signal.SIGTERM,signal.SIGINT,signal.SIGHUP): handlers[signum]=signal.signal(signum,interrupted)
        repo=os.getcwd()
        if os.path.realpath(repo)!=repo or os.path.realpath(source_root)!=source_root: raise Rejected()
        build=OwnedDirectory.create('/private/tmp/codex-proxy-phase0-build.'+os.urandom(3).hex())
        controller=build.path+'/phase0-capture'
        # Compilation precedes interpretation or access of the supplied stage.
        result=subprocess.run(['go','build','-o',controller,'./cmd/phase0-capture'],cwd=source_root,stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=120)
        if result.returncode: raise Rejected()
        os.chmod(controller,0o700)
        verb,*args=arguments
        allowed={'install':{'--stage','--dest','--approval-commit','--expect-state-sha256'},
                 'discard':{'--stage'},'rollback':{'--stage','--dest','--approval-commit'},
                 'finalize':{'--stage','--installed-state-sha256','--approval-commit','--evidence-commit'}}
        if verb not in allowed or len(args)%2: raise Rejected()
        values={}
        for at in range(0,len(args),2):
            if args[at] not in allowed[verb] or args[at] in values: raise Rejected()
            values[args[at]]=args[at+1]
        if set(values)!=allowed[verb]: raise Rejected()
        stage=values['--stage']
        if not re.fullmatch(r'/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}',stage): raise Rejected()
        def command(parts):
            result=subprocess.run([controller]+parts,cwd=repo,stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=120,env={**os.environ,'GOTRACEBACK':'none'})
            return result.returncode==0
        if verb=='install':
            scan=subprocess.run(['/bin/bash',source_root+'/scripts/run-phase0.sh','secret-scan','--repo',repo,'--stage',stage],stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=120)
            if scan.returncode or scan.stdout!=b'clean\n': raise Rejected()
            if not command(['legacy-compat-install']+args):
                # Task1 discard refuses a fsynced install-started stage. This
                # retains every post-mutation checkpoint and removes only a
                # verified pre-install abandonment after its final scan.
                command(['legacy-compat-stage-discard','--stage',stage])
                raise Rejected()
            if not command(['legacy-compat','--verify','--dest',values['--dest'],'--approval-commit',values['--approval-commit'],'--require-installed-target']): raise Rejected()
        elif verb=='rollback':
            if not command(['legacy-compat-evidence-rollback-append','--stage',stage,'--dest',repo+'/docs/PHASE0-GO-NO-GO.md']): raise Rejected()
            if not command(['legacy-compat-install-rollback']+args): raise Rejected()
            if not command(['legacy-compat','--verify-preinstall','--stage',stage,'--dest',values['--dest']]): raise Rejected()
            if not command(['legacy-compat-stage-discard','--stage',stage]): raise Rejected()
        elif not command(['legacy-compat-stage-'+verb]+args): raise Rejected()
        build.remove()
        print('verified')
        return 0
    except BaseException:
        print('phase0_probe_rejected')
        return 1
    finally:
        if build is not None:
            try: build.remove()
            except BaseException: pass
            build.close()
        for signum,handler in handlers.items(): signal.signal(signum,handler)

if __name__=='__main__':
    source_root=sys.argv[1]
    if len(sys.argv)>2 and sys.argv[2]=='recover': sys.exit(recover_main(sys.argv[3:]))
    if len(sys.argv)>2 and sys.argv[2]=='lifecycle': sys.exit(lifecycle_main(sys.argv[3:],source_root))
    sys.exit(capture_main(sys.argv[2:]))
# END PRIVATE CAPTURE SUPERVISOR
PY
}

phase0_capture() {
  # No resources exist before this trap. Foreground exec transfers ownership
  # to the birth-aware supervisor; there is no outer PID-only signal path.
  trap 'trap - EXIT INT TERM HUP; exit 1' EXIT INT TERM HUP
  capture_supervisor "$@"
}

case "${1-}" in
  secret-scan) shift; phase0_scan "$@" ;;
  capture) shift; phase0_capture "$@" ;;
  recover) phase0_capture "$@" ;;
  install|discard|rollback|finalize) phase0_capture lifecycle "$@" ;;
  *) printf '%s\n' phase0_probe_rejected >&2; exit 1 ;;
esac
