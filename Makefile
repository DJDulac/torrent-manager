# Every target here is a thin wrapper over a plain `python` command. The
# Makefile is a convenience, never a requirement: the project installs and
# tests with a Python toolchain alone.

VENV   ?= .venv
PY     := $(VENV)/bin/python
PIP    := $(VENV)/bin/pip
STAMP  := $(VENV)/.install-stamp

.PHONY: help venv install run test lint fmt typecheck jscheck check clean

help: ## Show this help
	@grep -hE '^[a-z-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  %-10s %s\n", $$1, $$2}'

$(PY):
	python3 -m venv $(VENV)

# Re-installs whenever the dependency declaration changes, so a pull that
# adds a package does not leave a stale environment behind.
$(STAMP): $(PY) pyproject.toml
	$(PIP) install --quiet --upgrade pip
	$(PIP) install --quiet --editable '.[dev]'
	@touch $(STAMP)

venv: $(STAMP) ## Create the virtualenv and install dependencies

install: $(STAMP) ## Alias for venv

run: $(STAMP) ## Run the server locally
	$(VENV)/bin/tm serve

test: $(STAMP) ## Run the tests
	$(VENV)/bin/pytest -q

lint: $(STAMP) ## Lint
	$(VENV)/bin/ruff check tm tests

fmt: $(STAMP) ## Format everything
	$(VENV)/bin/ruff format tm tests
	$(VENV)/bin/ruff check --fix tm tests

typecheck: $(STAMP) ## Type-check
	$(VENV)/bin/mypy

jscheck: $(STAMP) ## Parse the frontend module graph (needs no JS toolchain)
	$(PY) -m tools.jscheck tm/web/js/main.js

browser: $(STAMP) ## Drive the pages in headless Chromium (needs .[browser] and playwright install)
	$(VENV)/bin/pytest -m browser -rs tests/test_browser.py

check: lint typecheck test jscheck ## Everything CI would run

clean: ## Remove build artifacts
	rm -rf $(VENV) build dist *.egg-info .pytest_cache .ruff_cache .mypy_cache
	find . -name __pycache__ -type d -prune -exec rm -rf {} +
