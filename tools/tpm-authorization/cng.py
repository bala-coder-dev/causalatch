"""Current-user CNG signing with the Platform KSP. No key creation or private export."""

import ctypes as ct
from ctypes import wintypes as win
import os
import struct

from cryptography.hazmat.primitives.asymmetric import ec

PROVIDER = "Microsoft Platform Crypto Provider"
KEY_ID = "CausaLatch-TPM-Test"
SILENT = 0x40
HANDLE = ct.c_void_p


class CNGError(ValueError):
    pass


def check(status, operation):
    if status:
        raise CNGError(f"{operation} failed (0x{status & 0xffffffff:08x})")


def native():
    if os.name != "nt":
        raise CNGError("Windows Platform KSP is required")
    dll = ct.WinDLL("ncrypt.dll")
    ph, pnum = ct.POINTER(HANDLE), ct.POINTER(win.DWORD)
    number, name, data = win.DWORD, win.LPCWSTR, ct.c_void_p
    for function, args in {
        "NCryptOpenStorageProvider": (ph, name, number),
        "NCryptOpenKey": (HANDLE, ph, name, number, number),
        "NCryptGetProperty": (HANDLE, name, data, number, pnum, number),
        "NCryptExportKey": (HANDLE, HANDLE, name, data, data, number, pnum, number),
        "NCryptSignHash": (HANDLE, data, data, number, data, number, pnum, number),
        "NCryptFreeObject": (HANDLE,),
    }.items():
        fn = getattr(dll, function)
        fn.argtypes = args
        fn.restype = win.LONG
    return dll


class PlatformKey:
    def __init__(self, name=KEY_ID, provider=PROVIDER):
        if provider != PROVIDER:
            raise CNGError("provider is not the Microsoft Platform Crypto Provider")
        self.name = name
        self.provider = HANDLE()
        self.key = HANDLE()

    def __enter__(self):
        self.dll = native()
        try:
            check(self.dll.NCryptOpenStorageProvider(ct.byref(self.provider), PROVIDER, 0),
                  "open Platform KSP")
            self.impl_type = self.number(self.provider, "Impl Type")
            # Hardware bit required. Software and virtual isolation bits are disallowed.
            if not self.impl_type & 1 or self.impl_type & (2 | 0x20):
                raise CNGError("unsupported hardware provider implementation flags")
            check(self.dll.NCryptOpenKey(self.provider, ct.byref(self.key), self.name, 0, SILENT),
                  "open current-user key")
            self.export_policy = self.number(self.key, "Export Policy")
            if self.export_policy != 0:
                raise CNGError("CNG key export policy must be zero")
            # The Platform KSP can report a machine key as 0x01. Accept only
            # the unambiguous current-user value, independent of open flags.
            if self.number(self.key, "Key Type") != 0 or self.number(self.key, "Length") != 256:
                raise CNGError("expected a current-user 256-bit key")
            if self.property(self.key, "Name").decode("utf-16-le").rstrip("\0") != self.name:
                raise CNGError("CNG returned a different key name")
            self.public_key = self.read_public_key()
            return self
        except BaseException:
            self.__exit__(None, None, None)
            raise

    def __exit__(self, *_):
        for handle in (self.key, self.provider):
            if handle:
                self.dll.NCryptFreeObject(handle)
                handle.value = None

    def property(self, handle, name):
        output = ct.create_string_buffer(512)
        size = win.DWORD()
        check(self.dll.NCryptGetProperty(handle, name, output, len(output), ct.byref(size), SILENT),
              f"read CNG {name}")
        return output.raw[:size.value]

    def number(self, handle, name):
        value = self.property(handle, name)
        if len(value) != 4:
            raise CNGError(f"invalid CNG {name} DWORD")
        return int.from_bytes(value, "little")

    def read_public_key(self):
        blob = ct.create_string_buffer(72)
        size = win.DWORD()
        check(self.dll.NCryptExportKey(self.key, None, "ECCPUBLICBLOB", None, blob, len(blob),
                                       ct.byref(size), SILENT), "read CNG public key")
        if size.value != 72 or struct.unpack_from("<4sI", blob.raw) != (b"ECS1", 32):
            raise CNGError("expected an ECDSA P-256 public key")
        x, y = (int.from_bytes(blob.raw[start:start + 32], "big") for start in (8, 40))
        return ec.EllipticCurvePublicNumbers(x, y, ec.SECP256R1()).public_key()

    def sign_sha256(self, digest):
        if len(digest) != 32:
            raise CNGError("expected a SHA-256 digest")
        signature = ct.create_string_buffer(64)
        size = win.DWORD()
        check(self.dll.NCryptSignHash(self.key, None, digest, len(digest), signature, len(signature),
                                      ct.byref(size), SILENT), "CNG sign")
        if size.value != 64:
            raise CNGError("invalid CNG P-256 signature length")
        return signature.raw
