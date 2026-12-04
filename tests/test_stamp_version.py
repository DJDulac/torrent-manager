"""Stamping a release's version from its tag."""

from __future__ import annotations

import shutil
from pathlib import Path

import pytest

from tools.stamp_version import stamp

ROOT = Path(__file__).resolve().parent.parent


@pytest.fixture
def tree(tmp_path: Path) -> Path:
    (tmp_path / "tm").mkdir()
    shutil.copy(ROOT / "tm" / "__init__.py", tmp_path / "tm" / "__init__.py")
    shutil.copy(ROOT / "pyproject.toml", tmp_path / "pyproject.toml")
    return tmp_path


def test_the_tag_becomes_the_version(tree: Path) -> None:
    assert stamp("v0.7.1", tree) == "0.7.1"
    assert '__version__ = "0.7.1"' in (tree / "tm" / "__init__.py").read_text()
    project = (tree / "pyproject.toml").read_text()
    assert 'version = "0.7.1"' in project
    assert project.count('version = "0.7.1"') == 1, "only the project's own"
    assert 'target-version = "py312"' in project, "a line merely ending in version is left"


@pytest.mark.parametrize("tag", ["0.7", "v1.2.3-rc1", "release-1.2.3", ""])
def test_anything_else_is_refused(tree: Path, tag: str) -> None:
    with pytest.raises(ValueError, match="not a release tag"):
        stamp(tag, tree)


def test_a_missing_version_line_is_refused(tree: Path) -> None:
    (tree / "tm" / "__init__.py").write_text("nothing here\n")
    with pytest.raises(ValueError, match="no version line"):
        stamp("v1.0.0", tree)
