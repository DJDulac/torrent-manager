"""HTML helpers shared by the site engines: filling in a form as a
browser would, reading the reason a login was refused, and a page's text."""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from html.parser import HTMLParser

__all__ = ["VOID", "Form", "forms", "login_message", "page_text"]

VOID = {
    "area",
    "base",
    "br",
    "col",
    "embed",
    "hr",
    "img",
    "input",
    "link",
    "meta",
    "source",
    "wbr",
}


@dataclass(slots=True)
class Form:
    action: str = ""
    #: What a browser would submit, by name.
    fields: dict[str, str] = field(default_factory=dict)
    #: The names of its password inputs, and of its text and email inputs,
    #: in page order: which is the username is whichever text input comes
    #: before the password.
    passwords: list[str] = field(default_factory=list)
    texts: list[str] = field(default_factory=list)


class _FormParser(HTMLParser):
    """Every form on the page with the fields a browser would submit: each
    named input with its value, checked boxes, selects and textareas —
    including the ones CSS hides. UNIT3D's invisible captcha checks that a
    hidden-by-style text field comes back, empty; its token is bound to the
    session, and to the User-Agent that loaded the form."""

    _SKIP = ("submit", "button", "image", "file", "reset")

    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.forms: list[Form] = []
        self._in_form = False
        self.captcha = False
        self._select: str | None = None
        self._select_value: str | None = None
        self._textarea: str | None = None

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        values = {k: v or "" for k, v in attrs}
        classes = values.get("class", "")
        if any(
            m in classes for m in ("g-recaptcha", "h-captcha", "cf-turnstile", "frc-captcha")
        ) or (
            # A visible captcha field. The hidden `_captcha` UNIT3D's stock
            # form carries is a honeypot, sent back as it came.
            tag == "input"
            and "captcha" in values.get("name", "").lower()
            and values.get("type", "text").lower() != "hidden"
        ):
            self.captcha = True
        if tag == "form":
            self._in_form = True
            self.forms.append(Form(action=values.get("action", "")))
            return
        if not self._in_form:
            return
        form = self.forms[-1]
        fields = form.fields
        name = values.get("name", "")
        kind = values.get("type", "text").lower()
        if tag == "input" and name:
            if kind == "password":
                form.passwords.append(name)
            elif kind in ("text", "email"):
                form.texts.append(name)
        if tag == "input" and name and kind not in self._SKIP:
            if kind in ("checkbox", "radio"):
                if "checked" in values:
                    fields[name] = values.get("value") or "on"
            else:
                fields[name] = values.get("value", "")
        elif tag == "select" and name:
            self._select, self._select_value = name, None
        elif tag == "option" and self._select is not None:
            if self._select_value is None or "selected" in values:
                self._select_value = values.get("value", "")
        elif tag == "textarea" and name:
            self._textarea = name
            fields[name] = ""

    def handle_data(self, data: str) -> None:
        if self._textarea is not None:
            self.forms[-1].fields[self._textarea] += data

    def handle_endtag(self, tag: str) -> None:
        if tag == "form":
            self._in_form = False
        elif tag == "select" and self._select is not None:
            if self._select_value is not None:
                self.forms[-1].fields[self._select] = self._select_value
            self._select = None
        elif tag == "textarea":
            self._textarea = None


def forms(html: str) -> tuple[list[Form], bool]:
    """Every form on the page, and whether the page shows a captcha."""
    parser = _FormParser()
    parser.feed(html)
    return parser.forms, parser.captcha


class _Messages(HTMLParser):
    """The text of the elements a site shows its errors in."""

    _CLASSES = re.compile(r"alert|error|invalid|danger|toast|flash|notification", re.I)

    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.found: list[str] = []
        self._stack: list[tuple[str, bool]] = []

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        if tag in VOID:
            return
        classes = dict(attrs).get("class") or ""
        inside = bool(self._stack and self._stack[-1][1])
        opens = not inside and bool(self._CLASSES.search(classes))
        if opens:
            self.found.append("")
        self._stack.append((tag, inside or opens))

    def handle_endtag(self, tag: str) -> None:
        for i in range(len(self._stack) - 1, -1, -1):
            if self._stack[i][0] == tag:
                del self._stack[i:]
                return

    def handle_data(self, data: str) -> None:
        if self._stack and self._stack[-1][1]:
            self.found[-1] += data


# What Laravel and UNIT3D say, wherever a theme puts it — a toast in a
# script included.
_KNOWN = re.compile(
    r"(These credentials do not match our records[^<\"']*"
    r"|Too many login attempts[^<\"']*"
    r"|[^<>\"']*\b(?:banned|disabled|not (?:yet )?activated|suspended)\b[^<>\"']*)",
    re.I,
)


def login_message(html: str, known_phrases: re.Pattern[str] | None = None) -> str:
    """The reason a login page gives for sending the form back, or ''.
    ``known_phrases`` is an engine's own wording, looked for first,
    wherever a theme puts it."""
    known = (known_phrases or _KNOWN).search(html)
    if known:
        return " ".join(known.group(1).split())[:200]
    parser = _Messages()
    parser.feed(html)
    for text in parser.found:
        cleaned = " ".join(text.split())
        if len(cleaned) >= 8:
            return cleaned[:200]
    return ""


_BLOCKS = {
    "p",
    "div",
    "li",
    "tr",
    "td",
    "th",
    "br",
    "dt",
    "dd",
    "table",
    "section",
    "header",
    "footer",
    "ul",
    "ol",
    "h1",
    "h2",
    "h3",
    "h4",
    "h5",
    "h6",
    "span",
    "a",
    "b",
    "strong",
    "font",
}


class _Text(HTMLParser):
    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.parts: list[str] = []
        self._skip = 0

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        if tag in ("script", "style"):
            self._skip += 1
        elif tag in _BLOCKS:
            self.parts.append(" | ")

    def handle_endtag(self, tag: str) -> None:
        if tag in ("script", "style"):
            self._skip = max(0, self._skip - 1)
        elif tag in _BLOCKS:
            self.parts.append(" | ")

    def handle_data(self, data: str) -> None:
        if not self._skip:
            self.parts.append(data)


def page_text(html: str) -> str:
    """A page's visible text on one line, element boundaries marked " | ",
    so a label and the value in the next cell stay within reach and apart
    from the rest."""
    parser = _Text()
    parser.feed(html)
    text = re.sub(r"[\s\u00a0]+", " ", "".join(parser.parts))
    return re.sub(r"(?:\s*\|\s*)+", " | ", text).strip(" |")
