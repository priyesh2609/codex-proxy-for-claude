package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/security"
	"codex-proxy-for-claude/internal/store"
	"context"
	"encoding/json"
	"golang.org/x/sys/unix"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestProbeRunWrapperKernelBirthSupervisor(t *testing.T) {
	script, err := os.ReadFile("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(script, []byte("# BEGIN PRIVATE CAPTURE SUPERVISOR\n"))
	end := bytes.Index(script, []byte("# END PRIVATE CAPTURE SUPERVISOR\n"))
	if start < 0 || end <= start {
		t.Fatal("private kernel-birth supervisor unavailable")
	}
	source := script[start:end]
	harness := `
import subprocess
child = subprocess.Popen(['/bin/sleep','30'], start_new_session=True)
other = subprocess.Popen(['/bin/sleep','30'], start_new_session=True)
try:
    supervisor = Supervisor(os.getpid())
    supervisor.register(child.pid)
    try: supervisor.register(child.pid)
    except Rejected: pass
    else: raise AssertionError('duplicate registered')
    record = supervisor.records[child.pid]
    supervisor.records[child.pid] = record[:-1] + (record[-1] + 1,)
    try: supervisor.abort(child.pid)
    except Rejected: pass
    else: raise AssertionError('substituted birth accepted')
    assert child.poll() is None and other.poll() is None
    supervisor.records[child.pid] = record
    supervisor.abort(child.pid)
    child.wait(timeout=5)
    supervisor.done(child.pid)
    assert not supervisor.records and other.poll() is None
    try: supervisor.done(child.pid)
    except Rejected: pass
    else: raise AssertionError('duplicate deregistered')
    for malformed in (b'register 0\n', b'register +2\n', b'close 2\nextra', b'unknown 2\n'):
        try: supervisor.request(malformed)
        except Rejected: pass
        else: raise AssertionError('malformed record accepted')
finally:
    for process in (child, other):
        if process.poll() is None: process.kill()
        process.wait(timeout=5)
reader,writer=os.pipe()
parent=os.fork()
if parent==0:
    os.close(reader)
    guardian=os.fork()
    if guardian==0:
        os.setsid()
        os.write(writer,str(os.getpid()).encode()+b'\n')
        time.sleep(30)
        os._exit(0)
    time.sleep(30)
    os._exit(0)
os.close(writer)
guardian=int(os.read(reader,32))
os.close(reader)
supervisor=Supervisor(parent)
try:
    supervisor.register(guardian)
    os.kill(parent,signal.SIGKILL)
    os.waitpid(parent,0)
    supervisor.validate(guardian)
    supervisor.abort(guardian)
finally:
    if birth(parent) is not None:
        os.kill(parent,signal.SIGKILL)
        os.waitpid(parent,0)
    if birth(guardian) is not None:
        os.kill(guardian,signal.SIGKILL)
`
	program := "__name__ = 'hermetic_supervisor_test'\n" + string(source) + harness
	command := exec.Command("python3", "-I", "-S", "-c", program)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("kernel identity supervisor: %v %s", err, output)
	}
}

func TestProbeRunWrapperOwnedDirectoryCleanup(t *testing.T) {
	script, err := os.ReadFile("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(script, []byte("# BEGIN PRIVATE CAPTURE SUPERVISOR\n"))
	end := bytes.Index(script, []byte("# END PRIVATE CAPTURE SUPERVISOR\n"))
	if start < 0 || end <= start {
		t.Fatal("private supervisor unavailable")
	}
	harness := `
import tempfile
parent = os.path.realpath(tempfile.mkdtemp())
path = parent+'/owned'
owned = OwnedDirectory.create(path)
try:
    assert stat.S_IMODE(os.stat(path).st_mode)==0o700
    with open(path+'/raw','wb') as output: output.write(b'fixture')
    os.rename(path,path+'-original')
    os.mkdir(path,0o700)
    try: owned.remove()
    except Rejected: pass
    else: raise AssertionError('substituted directory removed')
    assert os.path.isdir(path)
    os.rmdir(path)
    os.rename(path+'-original',path)
    owned.remove()
    assert not os.path.exists(path)
    owned.remove()
finally:
    owned.close()
    os.rmdir(parent)
`
	command := exec.Command("python3", "-I", "-S", "-c", "__name__='hermetic_supervisor_test'\n"+string(script[start:end])+harness)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("owned directory cleanup: %v %s", err, output)
	}
}

func TestProbeRunWrapperAcceptsControllerRemovedDirectory(t *testing.T) {
	script, err := os.ReadFile("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(script, []byte("# BEGIN PRIVATE CAPTURE SUPERVISOR\n"))
	end := bytes.Index(script, []byte("# END PRIVATE CAPTURE SUPERVISOR\n"))
	if start < 0 || end <= start {
		t.Fatal("private supervisor unavailable")
	}
	// The controller erases its phase directories itself on success; the
	// wrapper must accept that removal on every platform (APFS keeps
	// st_nlink at 2 for an open, removed directory) but still reject a
	// directory that was only renamed away.
	harness := `
import tempfile
parent = os.path.realpath(tempfile.mkdtemp())
path = parent+'/owned'
owned = OwnedDirectory.create(path)
with open(path+'/raw','wb') as output: output.write(b'fixture')
os.unlink(path+'/raw')
os.rmdir(path)
owned.remove()
assert owned.removed
owned.close()
moved = OwnedDirectory.create(path)
os.rename(path,path+'-away')
try: moved.remove()
except Rejected: pass
else: raise AssertionError('renamed-away directory accepted as removed')
assert os.listdir(path+'-away')==[]
moved.close()
os.rmdir(path+'-away')
os.rmdir(parent)
`
	command := exec.Command("python3", "-I", "-S", "-c", "__name__='hermetic_supervisor_test'\n"+string(script[start:end])+harness)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("controller-removed directory: %v %s", err, output)
	}
}

func TestProbeRunWrapperControllerCrashCleanup(t *testing.T) {
	script, err := os.ReadFile("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(script, []byte("# BEGIN PRIVATE CAPTURE SUPERVISOR\n"))
	end := bytes.Index(script, []byte("# END PRIVATE CAPTURE SUPERVISOR\n"))
	if start < 0 || end <= start {
		t.Fatal("private supervisor unavailable")
	}
	harness := `
import tempfile
parent = os.path.realpath(tempfile.mkdtemp())
owned = [OwnedDirectory.create(parent+'/'+name) for name in ('native','pro','stage')]
try:
    program = '''import os,signal,stat
assert len(os.read(4,1024).splitlines())==2
for fd in (5,6,7): assert stat.S_ISDIR(os.fstat(fd).st_mode)
os.kill(os.getpid(),signal.SIGKILL)
'''
    status = run_controller(sys.executable, ['-I','-S','-c',program], owned, 5)
    assert status == 'unknown'
    for directory in owned:
        directory.remove()
        assert not os.path.exists(directory.path)
    program = 'import os; os.write(1,b"unchanged\\n")'
    owned = [OwnedDirectory.create(parent+'/'+name) for name in ('native','pro','stage')]
    assert run_controller(sys.executable,['-I','-S','-c',program],owned,5)=='unchanged'
finally:
    for directory in owned:
        directory.remove()
        directory.close()
    os.rmdir(parent)
`
	command := exec.Command("python3", "-I", "-S", "-c", "__name__='hermetic_supervisor_test'\n"+string(script[start:end])+harness)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("controller crash cleanup: %v %s", err, output)
	}
}

func TestProbeRunWrapperSignalBeforeResource(t *testing.T) {
	script, err := os.ReadFile("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(script, []byte("# BEGIN PRIVATE CAPTURE SUPERVISOR\n"))
	end := bytes.Index(script, []byte("# END PRIVATE CAPTURE SUPERVISOR\n"))
	if start < 0 || end <= start {
		t.Fatal("supervisor missing")
	}
	harness := `
os.chdir('../..')
attempted=[]
def interrupt_before_create(path):
    attempted.append(path)
    signal.raise_signal(signal.SIGTERM)
    raise AssertionError('signal did not stop resource creation')
OwnedDirectory.create=staticmethod(interrupt_before_create)
with socket.socket() as listener:
    listener.bind(('127.0.0.1',0))
    port=listener.getsockname()[1]
assert capture_main(['--listen','127.0.0.1:'+str(port),'--timeout','30m','--pro-auth-file','/hermetic/absent/auth.json','--','claude'])==1
assert len(attempted)==1
assert not os.path.exists(attempted[0])
`
	command := exec.Command("python3", "-I", "-S", "-c", "__name__='hermetic_supervisor_test'\n"+string(script[start:end])+harness)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("pre-resource interruption: %v %s", err, output)
	}
}

func TestProbeRunWrapperDurableGuardianBinding(t *testing.T) {
	f := newCompatFixture(t)
	owned, err := newProbeOwnership(f.stage)
	if err != nil {
		t.Fatal(err)
	}
	defer owned.destroy()
	dir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("public executable fixture"), 0700) != nil || security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil || security.BindScanner(f.repo, f.stage, binary) != nil {
		t.Fatal("binding")
	}
	script, err := os.ReadFile("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(script, []byte("# BEGIN PRIVATE CAPTURE SUPERVISOR\n"))
	end := bytes.Index(script, []byte("# END PRIVATE CAPTURE SUPERVISOR\n"))
	harness := `
binding=GuardianBinding(sys.argv[1],sys.argv[2],sys.argv[3])
original=os.pread(binding.fd,8192,0)
identity=os.fstat(binding.fd).st_ino
child=subprocess.Popen(['/bin/sleep','30'],start_new_session=True)
try:
    supervisor=Supervisor(os.getpid(),binding)
    supervisor.register(child.pid)
    active=os.pread(binding.fd,8192,0)
    assert len(active)==len(original) and os.fstat(binding.fd).st_ino==identity
    assert json.loads(active)['guardian']['active']=='1'
    assert json.loads(active)['guardian']['pid']==str(child.pid).zfill(10)
    supervisor.abort(child.pid)
    child.wait(timeout=5)
    supervisor.done(child.pid)
    assert os.pread(binding.fd,8192,0)==original
    child2=subprocess.Popen(['/bin/sleep','30'],start_new_session=True)
    try:
        supervisor2=Supervisor(os.getpid(),binding)
        actual_fsync=os.fsync
        os.fsync=lambda fd: (_ for _ in ()).throw(OSError('fixture failure'))
        try: supervisor2.register(child2.pid)
        except OSError: pass
        else: raise AssertionError('registration ACK possible before durable record')
        os.fsync=actual_fsync
        # The disk may contain active bytes even though fsync failed: no ACK,
        # no key release, and no automatic cleanup authority from stale memory.
        binding.close()
        binding=GuardianBinding(sys.argv[1],sys.argv[2],sys.argv[3])
        value=birth(child2.pid)
        real_birth=birth
        birth=lambda pid: value[:4]+(value[4]+1,value[5]) if pid==child2.pid else real_birth(pid)
        real_killpg=os.killpg
        os.killpg=lambda *args: (_ for _ in ()).throw(AssertionError('unrelated signal'))
        try: binding.recover_guardian()
        except RecoveryRequired: pass
        else: raise AssertionError('reused guardian identity accepted')
        birth=real_birth;os.killpg=real_killpg
        child2.kill();child2.wait(timeout=5)
        try: binding.recover_guardian()
        except RecoveryRequired: pass
        else: raise AssertionError('absent active guardian accepted')
        # Only the original supervisor may clear after its empty-group proof.
        supervisor2.binding=binding
        supervisor2.done(child2.pid)
        binding.close()
        binding=GuardianBinding(sys.argv[1],sys.argv[2],sys.argv[3])
        binding.recover_guardian()
    finally:
        os.fsync=actual_fsync;birth=real_birth;os.killpg=real_killpg
        if child2.poll() is None: child2.kill()
        child2.wait(timeout=5)
    os.pwrite(binding.fd,b'x',0)
    try: binding.validate()
    except Rejected: pass
    else: raise AssertionError('torn guardian record accepted')
finally:
    if child.poll() is None: child.kill()
    child.wait(timeout=5)
    binding.close()
`
	command := exec.Command("python3", "-I", "-S", "-c", "__name__='hermetic_supervisor_test'\n"+string(script[start:end])+harness, f.repo, f.stage, binary)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("durable guardian binding: %v %s", err, output)
	}
}

func TestProbeRunOwnershipRetainsUncertainGuardian(t *testing.T) {
	f := newCompatFixture(t)
	owned, err := newProbeOwnership(f.stage)
	if err != nil {
		t.Fatal(err)
	}
	paths, _ := probeOwnedPaths(f.stage)
	defer func() {
		for _, path := range paths {
			os.RemoveAll(path)
		}
	}()
	owned.supervisor = &probeSupervisor{}
	if owned.supervisor.call("register", 123) == nil {
		t.Fatal("invalid supervisor accepted")
	}
	if owned.remove(0) == nil {
		t.Fatal("uncertain guardian allowed directory removal")
	}
	owned.destroy()
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("uncertain phase directory removed")
		}
	}
}

func TestProbeRunWrapperRecoveryInactive(t *testing.T) {
	f := newCompatFixture(t)
	owned, err := newProbeOwnership(f.stage)
	if err != nil {
		t.Fatal(err)
	}
	defer owned.destroy()
	entries, _ := os.ReadDir(f.stage)
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(f.stage, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	dir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("#!/bin/sh\nprintf 'clean\\n'\n"), 0700) != nil || security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil || security.BindScanner(f.repo, f.stage, binary) != nil {
		t.Fatal("binding")
	}
	script, _ := filepath.Abs("../../scripts/run-phase0.sh")
	reject := func() {
		t.Helper()
		command := exec.Command("/bin/bash", script, "recover", "--stage", f.stage)
		command.Dir = f.repo
		if output, err := command.CombinedOutput(); err == nil || string(output) != "manual_recovery_required\n" {
			t.Fatalf("unsafe recovery: %v %s", err, output)
		}
		for _, path := range []string{f.stage, dir, owned.dirs[0].path, owned.dirs[1].path} {
			if _, err := os.Lstat(path); err != nil {
				t.Fatal("rejected recovery deleted a directory")
			}
		}
	}
	if os.WriteFile(filepath.Join(f.stage, "stage.json"), []byte("published fixture"), 0600) != nil {
		t.Fatal("stage fixture")
	}
	reject()
	if os.Remove(filepath.Join(f.stage, "stage.json")) != nil {
		t.Fatal("stage cleanup")
	}
	phase := owned.dirs[0].path
	if os.Rename(phase, phase+"-saved") != nil || os.Mkdir(phase, 0700) != nil {
		t.Fatal("substitution")
	}
	t.Cleanup(func() { os.RemoveAll(phase + "-saved") })
	reject()
	if os.Remove(phase) != nil || os.Rename(phase+"-saved", phase) != nil {
		t.Fatal("restore")
	}
	command := exec.Command("/bin/bash", script, "recover", "--stage", f.stage)
	command.Dir = f.repo
	if output, err := command.CombinedOutput(); err != nil || string(output) != "verified\n" {
		t.Fatalf("inactive recovery: %v %s", err, output)
	}
	for _, path := range []string{f.stage, dir, owned.dirs[0].path, owned.dirs[1].path, "/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatal("owned recovery directory survived")
		}
	}
}

func TestProbeRunOwnershipPreAuthAndSubstitution(t *testing.T) {
	f := newCompatFixture(t)
	owned, err := newProbeOwnership(f.stage)
	if err != nil {
		t.Fatalf("fresh pre-auth ownership failed: %v", err)
	}
	defer owned.destroy()
	for i, mode := range []string{"native", "pro"} {
		want := "/private/tmp/codex-proxy-phase0-" + mode + "." + f.stage[len(f.stage)-6:]
		if owned.dirs[i].path != want || owned.dirs[i].check() != nil {
			t.Fatal("owned directory not suffix-bound")
		}
		info, err := os.Stat(want)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatal("owned directory not private")
		}
	}
	if _, err = newProbeOwnership(f.stage); err == nil {
		t.Fatal("preexisting phase directories accepted")
	}
	path := owned.dirs[0].path
	if os.Mkdir(filepath.Join(path, "nested"), 0700) != nil || os.WriteFile(filepath.Join(path, "nested", "owned-secret"), []byte("SYNTHETIC_CLEANUP_CANARY"), 0600) != nil {
		t.Fatal("owned secret fixture")
	}
	if os.Rename(path, path+"-old") != nil || os.Mkdir(path, 0700) != nil {
		t.Fatal("substitution fixture")
	}
	t.Cleanup(func() { os.RemoveAll(path + "-old"); os.RemoveAll(path) })
	if os.WriteFile(filepath.Join(path, "unrelated"), []byte("fixture"), 0600) != nil {
		t.Fatal("fixture write")
	}
	if owned.remove(0) == nil {
		t.Fatal("directory substitution not rejected")
	}
	if _, err = os.Stat(filepath.Join(path, "unrelated")); err != nil {
		t.Fatal("replacement directory was deleted")
	}
	if entries, e := os.ReadDir(path + "-old"); e != nil || len(entries) != 0 {
		t.Fatal("held renamed secret tree was not emptied")
	}
}

var cleanupEntered chan string
var cleanupRelease chan struct{}

func testProbeCleanupBoundary(path string) {
	if cleanupEntered != nil {
		cleanupEntered <- path
		<-cleanupRelease
	}
}

func TestProbeRunOwnershipCleanupBoundary(t *testing.T) {
	if os.Getenv("CODEX_TEST_ERASE_BARRIER") != "1" {
		source, err := os.ReadFile("probe_process.go")
		if err != nil {
			t.Fatal(err)
		}
		needle := []byte("\tpathErr := dir.check()\n")
		if bytes.Count(source, needle) != 1 {
			t.Fatal("cleanup boundary unavailable")
		}
		source = bytes.Replace(source, needle, append(append([]byte(nil), needle...), []byte("\ttestProbeCleanupBoundary(dir.path)\n")...), 1)
		dir := t.TempDir()
		replacement := filepath.Join(dir, "probe_process.go")
		if os.WriteFile(replacement, source, 0600) != nil {
			t.Fatal("overlay write")
		}
		original, err := filepath.Abs("probe_process.go")
		if err != nil {
			t.Fatal(err)
		}
		metadata, _ := json.Marshal(map[string]any{"Replace": map[string]string{original: replacement}})
		path := filepath.Join(dir, "overlay.json")
		if os.WriteFile(path, metadata, 0600) != nil {
			t.Fatal("overlay metadata")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, "go", "test", "-overlay", path, "-run", "^TestProbeRunOwnershipCleanupBoundary$", "-count=1", ".")
		command.Env = append(os.Environ(), "CODEX_TEST_ERASE_BARRIER=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("deterministic cleanup overlay: %v %s", err, output)
		}
		return
	}
	f := newCompatFixture(t)
	owned, err := newProbeOwnership(f.stage)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cleanupEntered = nil; cleanupRelease = nil; owned.destroy() }()
	path := owned.dirs[0].path
	original := path + "-moved"
	t.Cleanup(func() { os.RemoveAll(original); os.RemoveAll(path) })
	if os.WriteFile(filepath.Join(path, "secret"), []byte("owned fixture bytes"), 0600) != nil {
		t.Fatal("secret fixture")
	}
	held, err := os.Open(filepath.Join(path, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	cleanupEntered = make(chan string, 1)
	cleanupRelease = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- owned.remove(0) }()
	select {
	case got := <-cleanupEntered:
		if got != path {
			t.Fatal("wrong boundary")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("boundary timeout")
	}
	if os.Rename(path, original) != nil || os.Mkdir(path, 0700) != nil || os.WriteFile(filepath.Join(path, "replacement"), []byte("preserve replacement"), 0600) != nil {
		t.Fatal("substitution")
	}
	close(cleanupRelease)
	if <-done == nil {
		t.Fatal("substitution accepted")
	}
	if b, e := os.ReadFile(filepath.Join(path, "replacement")); e != nil || string(b) != "preserve replacement" {
		t.Fatal("replacement bytes changed")
	}
	if entries, e := os.ReadDir(original); e != nil || len(entries) != 0 {
		t.Fatal("original held tree retained bytes")
	}
	if info, e := held.Stat(); e != nil || info.Size() != 0 {
		t.Fatal("unlinked owned file was not zeroed/truncated")
	}
	// Cleanup must be safely retryable: a second call after the rejected
	// substitution rejects again, deterministically, without touching the
	// replacement or disturbing the emptied-but-retained original tree.
	if err := owned.remove(0); err == nil {
		t.Fatal("retry after rejected substitution unexpectedly succeeded")
	}
	if b, e := os.ReadFile(filepath.Join(path, "replacement")); e != nil || string(b) != "preserve replacement" {
		t.Fatal("retry mutated replacement bytes")
	}
	if entries, e := os.ReadDir(original); e != nil || len(entries) != 0 {
		t.Fatal("retry mutated held original tree")
	}
}

func TestProbeRunOwnershipCleanupErrorStillErasesOwnedFiles(t *testing.T) {
	f := newCompatFixture(t)
	owned, err := newProbeOwnership(f.stage)
	if err != nil {
		t.Fatal(err)
	}
	defer owned.destroy()
	path := owned.dirs[0].path
	if os.WriteFile(filepath.Join(path, "owned"), []byte("owned fixture bytes"), 0600) != nil || unix.Mkfifo(filepath.Join(path, "device"), 0600) != nil {
		t.Fatal("error fixture")
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if os.WriteFile(outside, []byte("outside bytes"), 0600) != nil || os.Symlink(outside, filepath.Join(path, "link")) != nil {
		t.Fatal("link fixture")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ctx.Err() == nil || owned.remove(0) == nil {
		t.Fatal("invalid device cleanup accepted")
	}
	if _, e := os.Stat(filepath.Join(path, "owned")); !os.IsNotExist(e) {
		t.Fatal("ordinary owned bytes retained after another-entry error")
	}
	if b, e := os.ReadFile(outside); e != nil || string(b) != "outside bytes" {
		t.Fatal("followed symlink")
	}
	if os.Remove(filepath.Join(path, "device")) != nil || owned.remove(0) != nil {
		t.Fatal("cleanup not retryable")
	}
}

func TestProbeRunOwnershipAnonymousHandshake(t *testing.T) {
	o, _, _, _ := controllerFixture(t)
	owner, err := newProbeOwnership(o.Stage)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.destroy()
	for _, substitute := range []bool{true, false} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = writer.Write([]byte("0123456789abcdef0123456789abcdef\n" + o.Stage + "\n")); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		var files [3]*os.File
		for i, path := range []string{owner.dirs[0].path, owner.dirs[1].path, o.Stage} {
			files[i], err = os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
		}
		if substitute {
			files[0], files[1] = files[1], files[0]
		}
		got, err := readProbeOwnership(o.Stage, reader, files)
		if substitute {
			if err == nil {
				got.destroy()
				t.Fatal("cross-mode descriptor substitution accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal("exact anonymous ownership handshake rejected")
		}
		got.destroy()
	}
}

func TestProbeRunOwnedRestartKeepsOneKey(t *testing.T) {
	o := guardedProbeOptions(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o.Listen = l.Addr().String()
	l.Close()
	cap, err := newProbeCapability(o)
	if err != nil {
		t.Fatal(err)
	}
	defer cap.dir.close()
	o.Capability = cap
	db, err := store.Open(o.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.IssueSecret(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	defer key.Destroy()
	cap.gateway = &probeGateway{mode: "native", keys: keys}
	server := &probeServing{options: o}
	if err = server.start(context.Background()); err != nil {
		t.Fatalf("initial owned server failed: %v", err)
	}
	defer server.stop()
	old := append([]byte(nil), server.startup.data...)
	if err = server.restart(context.Background()); err != nil {
		t.Fatalf("owned restart failed: %v", err)
	}
	if bytes.Equal(old, server.startup.data) || server.generation != 2 {
		t.Fatal("restart reused startup identity")
	}
	records, err := keys.List(context.Background())
	if err != nil || len(records) != 1 {
		t.Fatal("restart changed key hash count")
	}
	if cap.consume(o) == nil {
		t.Fatal("old startup capability replayed")
	}
}

func TestProbeRunOutputBoundAndDestroy(t *testing.T) {
	output := &ownedOutput{limit: 8}
	if n, err := output.Write([]byte("fixture")); err != nil || n != 7 {
		t.Fatalf("bounded write rejected: %v", err)
	}
	alias := output.bytes
	if _, err := output.Write([]byte("overflow")); err == nil {
		t.Fatal("output overflow accepted")
	}
	output.Destroy()
	if len(output.bytes) != 0 || !bytes.Equal(alias, make([]byte, len(alias))) {
		t.Fatal("output not zeroed")
	}
}

func TestProbeRunPipeTransferAndCancellation(t *testing.T) {
	key := &clientkeys.IssuedSecret{Bytes: append([]byte("cdx_"), []byte("01234567890123456789012345678901")...)}
	alias := key.Bytes
	out, err := runOwnedProcess(context.Background(), processOptions{Path: "/bin/sh", Args: []string{"-c", "n=$(wc -c <&3); test \"$n\" -eq 36; printf pipe-ok"}, Env: []string{"PATH=/usr/bin:/bin"}, Timeout: time.Second}, key)
	if err != nil {
		t.Fatalf("pipe launch failed: %v", err)
	}
	defer out.Destroy()
	if string(out.bytes) != "pipe-ok" || !bytes.Equal(alias, make([]byte, len(alias))) || len(key.Bytes) != 0 {
		t.Fatal("pipe transfer or destruction failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	out, err = runOwnedProcess(ctx, processOptions{Path: "/bin/sh", Args: []string{"-c", "sleep 30 & wait"}, Env: []string{"PATH=/usr/bin:/bin"}, Timeout: time.Second}, nil)
	if out != nil {
		out.Destroy()
	}
	if err == nil || time.Since(started) > 2*time.Second {
		t.Fatal("process group cancellation not bounded")
	}
}
