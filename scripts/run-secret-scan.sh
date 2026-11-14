#!/bin/bash
set -euo pipefail

# Build before interpreting any input path. Never use this build wrapper for a
# retained live stage: run-phase0 secret-scan uses only its bound executable.
trap 'trap - EXIT INT TERM HUP; exit 1' EXIT INT TERM HUP
exec python3 -I -S - "$@" <<'PY'
import hashlib, os, signal, stat, subprocess, sys, tempfile
class Rejected(Exception): pass
def interrupted(*unused): raise Rejected()
for signum in (signal.SIGTERM,signal.SIGINT,signal.SIGHUP): signal.signal(signum,interrupted)
directory=None
fd=None
identity=None
binary_identity=None
result='internal_failure'
status=1
try:
    directory=tempfile.mkdtemp(prefix='codex-proxy-secret-scan.',dir='/private/tmp')
    os.chmod(directory,0o700)
    fd=os.open(directory,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    held=os.fstat(fd)
    identity=(held.st_dev,held.st_ino,held.st_uid,held.st_mode)
    if identity[2]!=os.geteuid() or identity[3]!=stat.S_IFDIR|0o700: raise Rejected()
    binary=directory+'/secret-scan'
    built=subprocess.run(['go','build','-o',binary,'./cmd/secret-scan'],stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=120)
    if built.returncode: raise Rejected()
    os.chmod(binary,0o700)
    executable=os.open(binary,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK)
    try:
        value=os.fstat(executable)
        binary_identity=(value.st_dev,value.st_ino,value.st_mode,value.st_uid,value.st_size,value.st_mtime_ns)
        if not stat.S_ISREG(value.st_mode) or stat.S_IMODE(value.st_mode)!=0o700 or value.st_uid!=os.geteuid() or value.st_nlink!=1 or not 0<value.st_size<=256*1024*1024: raise Rejected()
        digest=hashlib.sha256()
        while True:
            chunk=os.read(executable,1024*1024)
            if not chunk: break
            digest.update(chunk)
        os.lseek(executable,0,0)
        verified=hashlib.sha256()
        while True:
            chunk=os.read(executable,1024*1024)
            if not chunk: break
            verified.update(chunk)
        if verified.digest()!=digest.digest(): raise Rejected()
        after=os.stat('secret-scan',dir_fd=fd,follow_symlinks=False)
        if (after.st_dev,after.st_ino,after.st_mode,after.st_uid,after.st_size,after.st_mtime_ns)!=binary_identity: raise Rejected()
        scanned=subprocess.run([binary]+sys.argv[1:],stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=120,env={'GOTRACEBACK':'none'})
        codes={b'clean\n':'clean',b'detected\n':'detected',b'invalid_input\n':'invalid_input',b'io_failure\n':'io_failure',b'canceled\n':'canceled',b'internal_failure\n':'internal_failure'}
        result=codes.get(scanned.stdout,'internal_failure')
        status=0 if scanned.returncode==0 and result=='clean' else 1
        if scanned.returncode and result=='clean': result='internal_failure'
    finally: os.close(executable)
except BaseException:
    result='internal_failure';status=1
finally:
    try:
        if fd is not None:
            now=os.lstat(directory)
            if (now.st_dev,now.st_ino,now.st_uid,now.st_mode)!=identity: raise Rejected()
            names=os.listdir(fd)
            if names:
                if names!=['secret-scan']: raise Rejected()
                value=os.stat('secret-scan',dir_fd=fd,follow_symlinks=False)
                if not stat.S_ISREG(value.st_mode) or value.st_uid!=os.geteuid() or value.st_nlink!=1: raise Rejected()
                if binary_identity is not None and (value.st_dev,value.st_ino,value.st_mode,value.st_uid,value.st_size,value.st_mtime_ns)!=binary_identity: raise Rejected()
                os.unlink('secret-scan',dir_fd=fd)
            os.fsync(fd)
            os.rmdir(directory)
            parent=os.open('/private/tmp',os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
            try: os.fsync(parent)
            finally: os.close(parent)
    except BaseException: result='internal_failure';status=1
    if fd is not None: os.close(fd)
print(result)
sys.exit(status)
PY
