"""Allow `python -m tm` as well as the installed `tm` console script."""

from tm.cli import main

if __name__ == "__main__":
    main()
