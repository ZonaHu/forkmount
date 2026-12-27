#!/usr/bin/env python3
"""record.py FILE COMMAND...

Runs a command in a terminal of its own and keeps what it prints there, with the times, as an asciicast (version 2).
"""
import fcntl
import json
import os
import pty
import struct
import sys
import termios
import time

COLUMNS, ROWS = 138, 31


def main() -> int:
    file, command = sys.argv[1], sys.argv[2:]
    os.makedirs(os.path.dirname(os.path.abspath(file)), exist_ok=True)
    child, terminal = pty.fork()
    if child == 0:
        fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLUMNS, 0, 0))
        os.environ["TERM"] = "xterm-256color"
        os.execvp(command[0], command)
    began = time.monotonic()
    rest = b""
    with open(file, "w", encoding="utf-8") as out:
        print(json.dumps({"version": 2, "width": COLUMNS, "height": ROWS}), file=out)
        while True:
            try:
                got = os.read(terminal, 65536)
            except OSError:  # Linux says so when the command has ended
                break
            if not got:
                break
            rest += got
            text = rest.decode("utf-8", "ignore")
            # A character that came in two halves waits for its second one.
            rest = rest[len(text.encode()):] if len(rest) - len(text.encode()) < 4 else b""
            print(json.dumps([round(time.monotonic() - began, 3), "o", text]), file=out)
            sys.stdout.write(text)
            sys.stdout.flush()
    return os.waitstatus_to_exitcode(os.waitpid(child, 0)[1])


if __name__ == "__main__":
    sys.exit(main())
