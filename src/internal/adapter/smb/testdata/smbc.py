"""An SMB3 client for the lock and lease tests, on impacket.

    smbc.py MODE PORT USER PASSWORD FILE [START LENGTH]

hold   takes an exclusive byte-range lock, prints "locked", and holds it
       until its input ends; then unlocks and closes
deny-write
       opens the file denying others writing, prints "opened", and keeps
       it open until its input ends
open-write
       tries opening the file for writing: "opened" or "refused"
lock   tries an exclusive byte-range lock: "locked" or "refused"
write  tries writing a byte at START: "wrote" or "refused"
lease  opens asking for a read-write-handle lease: "lease N", N the state
       granted, 0 for none
notify watches FILE, a folder ("" for the share's), as Explorer does:
       prints "ready" once it asked, then each change it is told of,
       "ADDED name" and so on, until none comes for START seconds

Failures the tests expect print "refused" and the NT status; anything else
raises. smbclient cannot take byte-range locks without SMB1's Unix
extensions, hence impacket. Its own lock() is broken on Python 3, so the
LOCK request is sent here.
"""
import os
import struct
import sys

from impacket import smb3, smb3structs as s3
from impacket.nt_errors import STATUS_SUCCESS
from impacket.smbconnection import SMBConnection, SessionError


def lock(smb, tree, fid, offset, length, flags):
    packet = smb.SMB_PACKET()
    packet['Command'] = s3.SMB2_LOCK
    packet['TreeID'] = tree
    el = s3.SMB2_LOCK_ELEMENT()
    el['Offset'], el['Length'], el['Flags'], el['Reserved'] = offset, length, flags, 0
    req = s3.SMB2Lock()
    req['FileID'] = fid
    req['LockCount'] = 1
    req['LockSequence'] = 0
    req['Locks'] = el.getData()
    packet['Data'] = req
    return smb.recvSMB(smb.sendSMB(packet)).isValidAnswer(STATUS_SUCCESS)


class Raw:
    def __init__(self, b):
        self.b = b

    def getData(self):
        return self.b


def lease(smb, tid, name):
    """Opens name asking for an RWH lease; returns the state granted."""
    answers = []
    recv = smb.recvSMB
    smb.recvSMB = lambda pid: answers.append(recv(pid)) or answers[-1]
    data = os.urandom(16) + struct.pack('<IIQ', 7, 0, 0)
    ctx = struct.pack('<IHHHHI', 0, 16, 4, 0, 24, len(data)) + b'RqLs' + bytes(4) + data
    fid = smb.create(tid, name, s3.FILE_READ_DATA, s3.FILE_SHARE_READ | s3.FILE_SHARE_WRITE,
                     0, s3.FILE_OPEN, 0, oplockLevel=s3.SMB2_OPLOCK_LEVEL_LEASE, createContexts=[Raw(ctx)])
    smb.recvSMB = recv
    raw = answers[-1].getData()
    i = raw.find(b'RqLs')
    state = struct.unpack('<I', raw[i + 24:i + 28])[0] if i >= 0 else 0
    smb.close(tid, fid)
    return state


ACTIONS = {1: 'ADDED', 2: 'REMOVED', 3: 'MODIFIED', 4: 'OLD_NAME', 5: 'NEW_NAME'}


def notify(smb, tid, name, idle):
    """Asks to be told of changes to a folder, again and again, and prints them."""
    fid = smb.create(tid, name, s3.FILE_LIST_DIRECTORY | s3.FILE_READ_ATTRIBUTES,
                     s3.FILE_SHARE_READ | s3.FILE_SHARE_WRITE | s3.FILE_SHARE_DELETE, s3.FILE_DIRECTORY_FILE, s3.FILE_OPEN, 0)
    smb._timeout = idle
    ready = False
    while True:
        packet = smb.SMB_PACKET()
        packet['Command'] = s3.SMB2_CHANGE_NOTIFY
        packet['TreeID'] = tid
        req = s3.SMB2ChangeNotify()
        req['Flags'] = 0
        req['OutputBufferLength'] = 8192
        req['FileID'] = fid
        req['CompletionFilter'] = (s3.FILE_NOTIFY_CHANGE_FILE_NAME | s3.FILE_NOTIFY_CHANGE_DIR_NAME |
                                   s3.FILE_NOTIFY_CHANGE_ATTRIBUTES | s3.FILE_NOTIFY_CHANGE_SIZE | s3.FILE_NOTIFY_CHANGE_LAST_WRITE)
        req['Reserved'] = 0
        packet['Data'] = req
        pid = smb.sendSMB(packet)
        if not ready:
            print('ready', flush=True)
            ready = True
        try:
            ans = smb.recvSMB(pid)
        except Exception:
            return  # quiet for idle seconds
        if ans['Status'] != 0:
            print('status %#x' % ans['Status'], flush=True)
            continue
        buf = s3.SMB2ChangeNotify_Response(ans['Data'])['Buffer']
        off = 0
        while off < len(buf):
            nxt, action, ln = struct.unpack('<III', buf[off:off + 12])
            print(ACTIONS.get(action, action), buf[off + 12:off + 12 + ln].decode('utf-16-le'), flush=True)
            if nxt == 0:
                break
            off += nxt


def main():
    mode, port, user, pw, name = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5]
    c = SMBConnection('127.0.0.1', '127.0.0.1', sess_port=port)
    c.login(user, pw)
    tid = c.connectTree('media')
    smb = c.getSMBServer()
    if mode == 'notify':
        notify(smb, tid, name, float(sys.argv[6]))
        return
    if mode == 'lease':
        print('lease', lease(smb, tid, name), flush=True)
        return
    if mode in ('deny-write', 'open-write'):
        try:
            if mode == 'deny-write':
                fid = c.openFile(tid, name, desiredAccess=s3.FILE_READ_DATA, shareMode=s3.FILE_SHARE_READ)
                print('opened', flush=True)
                sys.stdin.read()
            else:
                fid = c.openFile(tid, name, desiredAccess=s3.FILE_WRITE_DATA, shareMode=s3.FILE_SHARE_READ | s3.FILE_SHARE_WRITE)
                print('opened', flush=True)
            c.closeFile(tid, fid)
        except (SessionError, smb3.SessionError) as e:
            code = e.getErrorCode() if hasattr(e, 'getErrorCode') else e.get_error_code()
            print('refused %#x' % code, flush=True)
        return
    start, length = int(sys.argv[6]), int(sys.argv[7]) if len(sys.argv) > 7 else 1
    access = s3.FILE_READ_DATA | (s3.FILE_WRITE_DATA if mode in ('hold', 'write') else 0)
    fid = c.openFile(tid, name, desiredAccess=access, shareMode=s3.FILE_SHARE_READ | s3.FILE_SHARE_WRITE)
    try:
        if mode == 'write':
            c.writeFile(tid, fid, b'x', start)
            print('wrote', flush=True)
            return
        lock(smb, tid, fid, start, length, s3.SMB2_LOCKFLAG_EXCLUSIVE_LOCK | s3.SMB2_LOCKFLAG_FAIL_IMMEDIATELY)
        print('locked', flush=True)
        if mode == 'hold':
            sys.stdin.read()
            lock(smb, tid, fid, start, length, s3.SMB2_LOCKFLAG_UNLOCK)
    except (SessionError, smb3.SessionError) as e:
        code = e.getErrorCode() if hasattr(e, 'getErrorCode') else e.get_error_code()
        print('refused %#x' % code, flush=True)
    finally:
        c.closeFile(tid, fid)


main()
