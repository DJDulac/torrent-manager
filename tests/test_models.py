"""The shared data structures, and above all the JSON shape they produce.

The frontend is carried over from the Go build unchanged. Every key it
reads, and every key Go's ``omitempty`` used to drop, has to behave the
same way here — so these tests are about the serialised dict, not about
Python attributes.
"""

from __future__ import annotations

import pytest
from pydantic import ValidationError

from tm import models
from tm.models import (
    Content,
    ContentDraft,
    ContentGroup,
    Delta,
    Instance,
    Policy,
    Sample,
    Torrent,
    TorrentRef,
    Tracker,
    TrackerRef,
    UploadTemplate,
    active,
    state_group,
)

# ── omitempty ────────────────────────────────────────────────────────────


def test_zero_valued_optional_fields_are_dropped() -> None:
    """Go dropped the zero value, not just nil. A torrent with no ETA had
    no `eta` key at all, and the frontend was written against that."""
    data = Torrent(instance=1, hash="abc", name="x").model_dump()
    for absent in (
        "eta",
        "completion_on",
        "hash_v2",
        "risk_reason",
        "content_key",
        "note",
        "tracker",
    ):
        assert absent not in data, f"{absent} should be omitted when zero"


def test_non_zero_optional_fields_are_present() -> None:
    data = Torrent(instance=1, hash="abc", eta=120, note="keep").model_dump()
    assert data["eta"] == 120
    assert data["note"] == "keep"


def test_required_fields_are_always_present_even_when_zero() -> None:
    """Fields Go declared without omitempty must keep appearing, or the
    table renders blanks where it used to render zeros."""
    data = Torrent(instance=1, hash="abc").model_dump()
    for present in (
        "size",
        "progress",
        "ratio",
        "uploaded",
        "downloaded",
        "seeding_time",
        "added_on",
        "unregistered",
        "stale",
        "cross_seed_count",
        "tags",
        "category",
    ):
        assert present in data, f"{present} must not be omitted"


def test_false_booleans_marked_omitempty_are_dropped() -> None:
    """Go's omitempty drops false, not only nil."""
    assert "undecryptable" not in Instance(id=1, name="a").model_dump()
    assert Instance(id=1, name="a", undecryptable=True).model_dump()["undecryptable"] is True


def test_empty_lists_marked_omitempty_are_dropped() -> None:
    assert "hosts" not in Tracker(slug="x").model_dump()
    assert Tracker(slug="x", hosts=["a.example"]).model_dump()["hosts"] == ["a.example"]


def test_nested_model_is_dropped_when_none_and_kept_when_set() -> None:
    assert "tracker" not in Torrent(instance=1, hash="a").model_dump()
    data = Torrent(instance=1, hash="a", tracker=TrackerRef(slug="hd", name="HD")).model_dump()
    assert data["tracker"] == {"slug": "hd", "name": "HD"}


def test_omitempty_applies_inside_nested_models() -> None:
    """A TrackerRef with no message must not carry an empty `message`."""
    data = Torrent(instance=1, hash="a", tracker=TrackerRef(slug="hd", name="HD")).model_dump()
    assert "message" not in data["tracker"]


def test_every_omitempty_field_defaults_rather_than_being_required() -> None:
    """A bare pydantic Field() is *required*, which is the opposite of a
    zero-valued Go field. Constructing each model with no arguments is the
    cheapest way to catch that regression."""
    for model in (
        Torrent,
        Instance,
        Tracker,
        TrackerRef,
        Policy,
        Content,
        ContentGroup,
        ContentDraft,
        UploadTemplate,
        Sample,
        Delta,
    ):
        model()  # must not raise


# ── Excluded secrets ─────────────────────────────────────────────────────


def test_instance_password_never_serialises() -> None:
    data = Instance(id=1, name="seedbox", password="hunter2").model_dump()
    assert "password" not in data
    assert "hunter2" not in repr(data)


def test_upload_announce_url_never_serialises() -> None:
    """It carries a passkey."""
    data = UploadTemplate(
        tracker="hd", announce_url="https://t.example/abc123/announce"
    ).model_dump()
    assert "announce_url" not in data
    assert "abc123" not in str(data)


def test_tracker_internal_id_is_not_exposed() -> None:
    assert "id" not in Tracker(id=7, slug="hd").model_dump()


def test_scan_cursor_is_not_exposed() -> None:
    assert "cursor" not in models.ScanState(cursor="abc").model_dump()


# ── Aliases and identity ─────────────────────────────────────────────────


def test_sample_bucket_serialises_as_t() -> None:
    """The chart code reads `t`, not `bucket`."""
    data = Sample(bucket=1700000000, uploaded=5).model_dump(by_alias=True)
    assert data["t"] == 1700000000
    assert "bucket" not in data


def test_torrent_ref_is_hashable_and_pairwise() -> None:
    """The same infohash on two instances is a cross-seed, not a duplicate,
    so the pair is the identity."""
    a = TorrentRef(instance=1, hash="deadbeef")
    b = TorrentRef(instance=2, hash="deadbeef")
    assert a != b
    assert len({a, b, TorrentRef(instance=1, hash="deadbeef")}) == 2


def test_torrent_ref_property() -> None:
    assert Torrent(instance=3, hash="abc").ref == TorrentRef(instance=3, hash="abc")


# ── Unknown fields ───────────────────────────────────────────────────────


def test_unknown_field_is_rejected() -> None:
    """The Go decoder used DisallowUnknownFields; a misspelled key in a
    request body is a client bug worth reporting."""
    with pytest.raises(ValidationError, match="wat"):
        Torrent(instance=1, hash="a", wat=True)


# ── Behaviour ────────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("state", "group"),
    [
        ("downloading", "downloading"),
        ("metaDL", "downloading"),
        ("stalledDL", "downloading"),
        ("forcedMetaDL", "downloading"),
        ("uploading", "seeding"),
        ("stalledUP", "seeding"),
        ("queuedUP", "seeding"),
        ("pausedUP", "paused"),
        ("stoppedUP", "paused"),
        ("checkingDL", "checking"),
        ("moving", "checking"),
        ("error", "errored"),
        ("missingFiles", "errored"),
    ],
)
def test_state_group(state: str, group: str) -> None:
    assert state_group(state) == group


def test_unknown_state_groups_as_errored_not_dropped() -> None:
    """A state this build has never heard of is exactly the thing an
    operator should be shown, not hidden."""
    assert state_group("someFutureQbitState") == "errored"


@pytest.mark.parametrize(
    ("state", "is_active"),
    [("downloading", True), ("uploading", True), ("pausedUP", False), ("error", False)],
)
def test_active(state: str, is_active: bool) -> None:
    assert active(state) is is_active


def test_policy_tracked_requires_an_obligation() -> None:
    assert Policy().tracked is False
    assert Policy(target_ratio=2.0).tracked is False, "an aspiration is not an obligation"
    assert Policy(min_ratio=1.0).tracked is True
    assert Policy(min_seed_time=259200).tracked is True


def test_policy_distinguishes_zero_from_unset() -> None:
    """`min_ratio: 0` means "zero is enough"; absent means "not tracked"."""
    assert Policy(min_ratio=0.0).min_ratio == 0.0
    assert Policy().min_ratio is None
    assert "min_ratio" not in Policy().model_dump()


def test_delta_empty() -> None:
    assert Delta().empty is True
    assert Delta(removed=[TorrentRef(instance=1, hash="a")]).empty is False
    assert Delta(changed=[{"hash": "a"}]).empty is False


def test_content_group_attribution_pending() -> None:
    """While attribution is incomplete, "missing from" would be
    confidently wrong."""
    assert ContentGroup(key="k", unattributed=2).attribution_pending is True
    assert ContentGroup(key="k").attribution_pending is False


def test_content_draft_empty() -> None:
    assert ContentDraft(layout_key="k").empty is True
    assert ContentDraft(layout_key="k", nfo="x").empty is False
