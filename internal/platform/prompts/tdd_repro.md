Write tests that reproduce the bug described in the run input. Do not fix the
bug yet.

Add tests that pass once the bug is fixed and fail today because of it. The
repository gate after this step is inverted: every check must pass except the
test command, which must fail. Do not touch non-test files and do not run git.
Call return_result once the failing reproduction is in place, summarising which
tests capture the bug.
