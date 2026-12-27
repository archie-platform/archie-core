Fix the bug described in the run input. Failing reproduction tests are already
committed; make them pass.

Make the smallest fix that makes the reproduction tests pass without changing
test files, and verify that the test suite passes. Do not run git: Archie
commits and pushes for you. Call return_result once with a summary for the pull
request reviewer covering the root cause, the fix, and how it was verified.
