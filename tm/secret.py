"""Encryption for the credentials that must stay recoverable: qBittorrent
passwords, the Prowlarr API key and tracker announce URLs. All three are
replayed to their services on every connection, so hashing is not an option.

The app's own login password is different — it is only ever verified, so it
is hashed with argon2id in :mod:`tm.auth` and is never decryptable.

Wire format, unchanged from the Go build so an existing ``tm.db`` keeps
working: XChaCha20-Poly1305 with a 24-byte nonce prepended to the
ciphertext, and the row's identity (``"instance:3"``) as associated data so
a ciphertext cannot be moved between rows.
"""

from __future__ import annotations

import base64
import os
from pathlib import Path

from nacl.bindings import (
    crypto_aead_xchacha20poly1305_ietf_decrypt,
    crypto_aead_xchacha20poly1305_ietf_encrypt,
    crypto_aead_xchacha20poly1305_ietf_KEYBYTES,
    crypto_aead_xchacha20poly1305_ietf_NPUBBYTES,
)

KEY_SIZE = crypto_aead_xchacha20poly1305_ietf_KEYBYTES
NONCE_SIZE = crypto_aead_xchacha20poly1305_ietf_NPUBBYTES

REDACTED = "<redacted>"


class UndecryptableError(Exception):
    """A ciphertext that does not open under the current key.

    Callers surface this per row rather than failing to start: losing the
    key means re-entering credentials, nothing worse.
    """


class SecretError(Exception):
    """A key that cannot be resolved, read or decoded."""


class Box:
    """Seals and opens values with XChaCha20-Poly1305."""

    __slots__ = ("_key",)

    def __init__(self, key: bytes) -> None:
        if len(key) != KEY_SIZE:
            raise SecretError(f"secret: key must be {KEY_SIZE} bytes, got {len(key)}")
        self._key = bytes(key)

    def seal(self, plaintext: str, ad: str) -> bytes:
        """Encrypt, binding the result to ``ad``. The nonce is prepended."""
        nonce = os.urandom(NONCE_SIZE)
        sealed = crypto_aead_xchacha20poly1305_ietf_encrypt(
            plaintext.encode(), ad.encode(), nonce, self._key
        )
        return nonce + sealed

    def open(self, blob: bytes, ad: str) -> str:
        """Reverse :meth:`seal`. A failure is ``UndecryptableError``."""
        if len(blob) < NONCE_SIZE:
            raise UndecryptableError("secret: cannot decrypt (wrong or rotated key?)")
        try:
            plain = crypto_aead_xchacha20poly1305_ietf_decrypt(
                blob[NONCE_SIZE:], ad.encode(), blob[:NONCE_SIZE], self._key
            )
        except Exception as err:  # nacl raises CryptoError; treat every failure alike
            raise UndecryptableError("secret: cannot decrypt (wrong or rotated key?)") from err
        return plain.decode()


def ad(kind: str, row_id: int) -> str:
    """Build the associated data for a row, e.g. ``ad("instance", 3)``."""
    return f"{kind}:{row_id}"


def generate_key() -> bytes:
    """Return a new random key."""
    return os.urandom(KEY_SIZE)


def encode(key: bytes) -> str:
    """Render a key for storage in a file or environment variable."""
    return base64.b64encode(key).decode()


def decode(text: str) -> bytes:
    """Parse a base64 key and check its length."""
    try:
        raw = base64.b64decode(text.strip(), validate=True)
    except (ValueError, base64.binascii.Error) as err:  # type: ignore[attr-defined]
        raise SecretError(f"secret: key is not valid base64: {err}") from err
    if len(raw) != KEY_SIZE:
        raise SecretError(f"secret: key must decode to {KEY_SIZE} bytes, got {len(raw)}")
    return raw


def resolve(inline: str, key_file: str, db_path: str) -> tuple[bytes, str]:
    """Find the encryption key, in the documented order: an inline value, a
    key file, or one generated next to the database on first run.

    Returns the key and a description of where it came from, so startup can
    log the source without logging the key.
    """
    if inline:
        return decode(inline), "config"
    if key_file:
        return _read_key_file(key_file), f"file:{key_file}"

    generated = Path(db_path + ".key")
    if generated.exists():
        return _read_key_file(str(generated)), f"file:{generated}"

    key = generate_key()
    parent = generated.parent
    try:
        parent.mkdir(parents=True, exist_ok=True)
    except OSError as err:
        raise SecretError(f"secret: creating {parent}: {err}") from err
    try:
        # 0600 from the moment it exists: a key that is briefly world-readable
        # is a key that was world-readable.
        fd = os.open(generated, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w") as handle:
            handle.write(encode(key) + "\n")
    except OSError as err:
        raise SecretError(f"secret: writing {generated}: {err}") from err
    return key, f"generated:{generated}"


def _read_key_file(path: str) -> bytes:
    try:
        raw = Path(path).read_text()
    except OSError as err:
        raise SecretError(f"secret: reading key file: {err}") from err
    return decode(raw)


def redact(value: str) -> str:
    """Replace a value with a fixed marker, preserving only whether it was
    set. Used wherever a secret would otherwise reach a log or a response."""
    return REDACTED if value else ""
