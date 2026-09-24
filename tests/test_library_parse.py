"""Release names → works. The names are real, from the instances and from
the Sharewood catalogue."""

from __future__ import annotations

import pytest

from tm.library.parse import clean_name, parse, title_key


@pytest.mark.parametrize(
    ("name", "title", "year"),
    [
        (
            "Boss Level (2020) MULTi VFI 2160p 10bit 4KLight DOLBY VISION BluRay DTS-HD MA 5.1 x265-QTZ.mkv",
            "Boss Level",
            2020,
        ),
        ("Basic.Instinct.2.2006.1080p.MULTI.BluRay.x264-1080", "Basic Instinct 2", 2006),
        ("Edith.et.Marcel.1983.FRENCH.1080p.WEB.H265-FW", "Edith et Marcel", 1983),
        ("BDE.2023.FRENCH.WiTH.AD.1080p.AMZN.WEB-DL.DDP5.1.H264-FCK", "BDE", 2023),
    ],
)
def test_movies(name: str, title: str, year: int) -> None:
    parsed = parse(name, "movie")
    assert (parsed.title, parsed.year) == (title, year)
    assert parsed.season is None and parsed.episode_from is None


def test_two_releases_of_one_movie_share_a_key() -> None:
    a = parse("Boss Level (2020) MULTi VFI 2160p 10bit BluRay x265-QTZ.mkv", "movie")
    b = parse("Boss.Level.2020.1080p.WEB.H264-GRP", "movie")
    assert a.key == b.key


def test_the_year_separates_remakes() -> None:
    assert parse("Dune.1984.1080p", "movie").key != parse("Dune.2021.1080p", "movie").key


def test_accents_do_not_split_a_work() -> None:
    assert parse("Amélie.2001.1080p", "movie").key == parse("Amelie 2001 720p", "movie").key
    assert parse("Amélie.2001.1080p", "movie").title == "Amélie", "the display title keeps them"


def test_a_clean_title_hint_wins_but_the_year_comes_from_the_name() -> None:
    parsed = parse("furiosa.2024.2160p.web", "movie", hint="Furiosa: A Mad Max Saga")
    assert parsed.title.startswith("Furiosa")
    assert parsed.year == 2024


@pytest.mark.parametrize(
    ("name", "season", "season_to", "episode", "episode_to"),
    [
        (
            "House.Of.The.Dragon.S03E08.FiNAL.MULTi.2160p.HMAX.WEB.DV.HDR.H265-BYOR.mkv",
            3,
            None,
            8,
            None,
        ),
        ("Show.Name.S02E03E04.1080p.WEB", 2, None, 3, 4),
        ("Show.Name.S01-S03.COMPLETE.1080p", 1, 3, None, None),
        ("Documentary.Series.S01", 1, None, None, None),
    ],
)
def test_series_positions(
    name: str, season: int, season_to: int | None, episode: int | None, episode_to: int | None
) -> None:
    parsed = parse(name, "series")
    assert (parsed.season, parsed.season_to, parsed.episode_from, parsed.episode_to) == (
        season,
        season_to,
        episode,
        episode_to,
    )


def test_every_episode_of_a_show_is_one_work() -> None:
    keys = {
        parse(n, "series").key
        for n in (
            "House.Of.The.Dragon.S03E08.MULTi.2160p.WEB",
            "House of the Dragon S01E01 1080p",
            "House.Of.The.Dragon.S02.COMPLETE.720p",
        )
    }
    assert keys == {"house of the dragon"}


def test_a_series_key_ignores_the_year() -> None:
    """One name carries "(2005)" and the next does not: still one show."""
    assert parse("Doctor.Who.2005.S01E01", "series").key == parse("Doctor.Who.S02E01", "series").key


@pytest.mark.parametrize(
    "name",
    [
        "Daft Punk - Random Access Memories (2013) [FLAC 24bit]",
        "Daft_Punk-Random_Access_Memories-WEB-FLAC-2013-GROUP",
    ],
)
def test_music_is_artist_and_album(name: str) -> None:
    parsed = parse(name, "music")
    assert parsed.title == "Daft Punk – Random Access Memories"
    assert parsed.key == "daft punk|random access memories"
    assert parsed.year == 2013


def test_books_keep_the_volume_on_the_release() -> None:
    parsed = parse("Asterix T12 - Asterix aux jeux olympiques.cbz", "book")
    assert (parsed.title, parsed.episode_from) == ("Asterix", 12)


def test_a_book_volume_range() -> None:
    parsed = parse("[BD] Serpieri - Druuna - Tome 1 à 4 - 2004 [cbr]", "book")
    assert parsed.title == "Serpieri - Druuna"
    assert (parsed.episode_from, parsed.episode_to) == (1, 4)


def test_a_book_without_a_volume_drops_the_uploader_tags() -> None:
    parsed = parse("[ALBUMX] Omphalos -Kim Jung Gi- EN CBZ-[philcap]", "book")
    assert "ALBUMX" not in parsed.title and "philcap" not in parsed.title


def test_generic_is_the_cleaned_name() -> None:
    parsed = parse("dorcel-what-is-love.mp4", "generic")
    assert parsed.title == "dorcel-what-is-love"
    assert parse("dorcel-what-is-love.mp4", "generic", hint="Dorcel - What Is Love").title == (
        "Dorcel - What Is Love"
    )


def test_an_unknown_kind_is_treated_as_generic() -> None:
    assert parse("Some.Thing.v2", "nonsense").title == "Some Thing v2"


def test_nothing_parses_to_an_empty_key() -> None:
    for kind in ("movie", "series", "music", "book", "generic"):
        for name in ("", "...", "[x]", "2019"):
            assert parse(name, kind).key, f"{kind} {name!r}"


def test_clean_name_keeps_a_dot_that_ends_a_word() -> None:
    assert clean_name("Mr. Robot") == "Mr. Robot"
    assert clean_name("Mr.Robot.S01.mkv") == "Mr Robot S01"


def test_title_key_matches_the_content_group_normaliser() -> None:
    assert title_key("Some.Release-GRP") == title_key("some release grp") == "some release grp"


def test_a_parenthesised_uploader_tag_is_not_the_title() -> None:
    parsed = parse("(BDX) Sunstone T01 à T07 (Stjepan Sejic) [Digitale 1920] (CBZ) FR", "book")
    assert parsed.title == "Sunstone"


def test_a_volume_range_that_repeats_its_marker() -> None:
    parsed = parse("(BDX) Sunstone T01 à T07 (Stjepan Sejic) [Digitale 1920] (CBZ) FR", "book")
    assert (parsed.episode_from, parsed.episode_to) == (1, 7)


def test_a_parenthesis_inside_the_title_stays() -> None:
    """Only a short tag in front is an uploader's; later parentheses are
    the title's."""
    parsed = parse("Le Peuple des Brumes (Integrale) T01", "book")
    assert parsed.title == "Le Peuple des Brumes (Integrale)"


@pytest.mark.parametrize(
    ("name", "title", "year"),
    [
        ("1670.S01.MULTi.DV.HDR.2160p.WEBRip.EAC3.5.1.x265-Amen", "1670", 0),
        ("1883.S01.PROPER.MULTi.VFF.SDR.2160p.WEB.EAC3.2.0.H265-FW", "1883", 0),
        ("1923.S01.PROPER.MULTi.VFF.1080p.WEB-DL.EAC3.5.1.H264-FW", "1923", 0),
        ("1883 (2021) S01E03", "1883", 2021),
    ],
)
def test_a_show_named_by_a_number(name: str, title: str, year: int) -> None:
    """guessit finds no title in these, and reads "1923" as a year."""
    parsed = parse(name, "series")
    assert (parsed.title, parsed.year, parsed.season) == (title, year, 1)
