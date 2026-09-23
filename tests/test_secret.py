"""Credential encryption.

The load-bearing test here is :func:`test_wire_format_is_pinned`. The live
database holds credentials sealed by the Go build, and if the construction
ever drifts — a different nonce length, IETF ChaCha20-Poly1305 instead of
XChaCha20, the nonce appended rather than prepended — every stored password
becomes unrecoverable and the only symptom is an instance that stops
polling. The golden vector makes that a failing test instead.
"""

from __future__ import annotations

import base64

import pytest

from tm import secret

KEY = bytes(range(32))

# Produced with the documented construction: XChaCha20-Poly1305, 24-byte
# nonce prepended to the ciphertext, AAD "instance:7".
GOLDEN = bytes.fromhex(
    "6465666768696a6b6c6d6e6f707172737475767778797a7b"
    "0f409ac29a5aa4f2e643ee48961dd9a63a5abc8b30f150f360cde1931a9e06"
)


def test_wire_format_is_pinned() -> None:
    box = secret.Box(KEY)
    assert box.open(GOLDEN, "instance:7") == "s3cret-passw0rd"


def test_nonce_is_prepended_and_24_bytes() -> None:
    assert secret.NONCE_SIZE == 24
    assert secret.KEY_SIZE == 32
    blob = secret.Box(KEY).seal("value", "instance:1")
    assert len(blob) == 24 + len("value") + 16  # nonce + plaintext + Poly1305 tag


def test_round_trip() -> None:
    box = secret.Box(secret.generate_key())
    blob = box.seal("hunter2", secret.ad("instance", 3))
    assert box.open(blob, "instance:3") == "hunter2"


def test_seal_is_randomised() -> None:
    """Two seals of the same value must differ, or the ciphertext leaks
    that two instances share a password."""
    box = secret.Box(KEY)
    assert box.seal("same", "instance:1") != box.seal("same", "instance:1")


def test_associated_data_binds_to_the_row() -> None:
    """A ciphertext must not be movable between rows: copying instance 3's
    password blob onto instance 4 should fail, not silently authenticate."""
    box = secret.Box(KEY)
    blob = box.seal("hunter2", secret.ad("instance", 3))
    with pytest.raises(secret.UndecryptableError):
        box.open(blob, secret.ad("instance", 4))


def test_wrong_key_is_undecryptable_not_a_crash() -> None:
    blob = secret.Box(secret.generate_key()).seal("x", "instance:1")
    with pytest.raises(secret.UndecryptableError):
        secret.Box(secret.generate_key()).open(blob, "instance:1")


def test_truncated_blob_is_undecryptable() -> None:
    with pytest.raises(secret.UndecryptableError):
        secret.Box(KEY).open(b"tooshort", "instance:1")


def test_tampered_ciphertext_is_rejected() -> None:
    box = secret.Box(KEY)
    blob = bytearray(box.seal("hunter2", "instance:1"))
    blob[-1] ^= 0x01
    with pytest.raises(secret.UndecryptableError):
        box.open(bytes(blob), "instance:1")


@pytest.mark.parametrize("size", [0, 16, 31, 33, 64])
def test_bad_key_size_is_rejected(size: int) -> None:
    with pytest.raises(secret.SecretError):
        secret.Box(bytes(size))


def test_encode_decode_round_trip() -> None:
    key = secret.generate_key()
    assert secret.decode(secret.encode(key)) == key


def test_decode_rejects_bad_base64_and_wrong_length() -> None:
    with pytest.raises(secret.SecretError):
        secret.decode("not base64 at all!!")
    with pytest.raises(secret.SecretError):
        secret.decode(base64.b64encode(b"short").decode())


def test_decode_tolerates_surrounding_whitespace() -> None:
    """The generated key file ends with a newline; reading it back must work."""
    key = secret.generate_key()
    assert secret.decode(f"  {secret.encode(key)}\n") == key


# ── Key resolution ───────────────────────────────────────────────────────


def test_resolve_prefers_inline(tmp_path) -> None:
    key = secret.generate_key()
    got, source = secret.resolve(secret.encode(key), "", str(tmp_path / "tm.db"))
    assert got == key
    assert source == "config"


def test_resolve_reads_key_file(tmp_path) -> None:
    key = secret.generate_key()
    path = tmp_path / "custom.key"
    path.write_text(secret.encode(key) + "\n")
    got, source = secret.resolve("", str(path), str(tmp_path / "tm.db"))
    assert got == key
    assert source.startswith("file:")


def test_resolve_generates_beside_the_database_once(tmp_path) -> None:
    db = tmp_path / "tm.db"
    first, source = secret.resolve("", "", str(db))
    assert source.startswith("generated:")
    assert (tmp_path / "tm.db.key").exists()

    # A second call must find the file, not overwrite it: regenerating would
    # silently orphan every credential already sealed under the first key.
    second, source = secret.resolve("", "", str(db))
    assert second == first
    assert source.startswith("file:")


def test_generated_key_file_is_not_world_readable(tmp_path) -> None:
    secret.resolve("", "", str(tmp_path / "tm.db"))
    mode = (tmp_path / "tm.db.key").stat().st_mode & 0o777
    assert mode == 0o600, f"key file mode {mode:o} exposes the key to other users"


def test_redact() -> None:
    assert secret.redact("hunter2") == "<redacted>"
    assert secret.redact("") == ""
