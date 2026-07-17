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


def main():
    mode, port, user, pw, name = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5]
    c = SMBConnection('127.0.0.1', '127.0.0.1', sess_port=port)
    c.login(user, pw)
    tid = c.connectTree('media')
    smb = c.getSMBServer()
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
