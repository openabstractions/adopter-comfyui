import os
from pathlib import Path
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from run import start_child  # noqa: E402


class StartChildTest(unittest.TestCase):
    # The fixture's Comfy writes to a pipe the runner reads into memory: a
    # failed start reports the last output, and no log file is written.
    def test_output_is_kept_in_memory_and_no_file_is_written(self):
        with tempfile.TemporaryDirectory() as directory:
            code = ("import sys\n"
                    "for n in range(2000): print('line', n)\n"
                    "print('Traceback: address in use', file=sys.stderr)\n"
                    "sys.exit(3)\n")
            process, output = start_child([sys.executable, "-I", "-c", code], directory, dict(os.environ))
            self.assertEqual(process.wait(timeout=30), 3)
            tail = output.text()
            self.assertIn("Traceback: address in use", tail)
            self.assertTrue(tail.endswith("line 1999" + os.linesep), tail[-200:])
            self.assertNotIn("line 0" + os.linesep, tail)
            self.assertLessEqual(len(tail.encode("utf-8")), 12000)
            self.assertEqual(list(Path(directory).rglob("*")), [])


if __name__ == "__main__":
    unittest.main()
