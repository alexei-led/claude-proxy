---
worth: yes
where: internal/managed/manual_test.go:80
added: 2026-12-15
---
# TestManagedRunReusesManualServer leaks its manual server when it fails

The test stops the manual server only on its last lines (`manual.Process.Signal`, `manual.Wait`). Any
`t.Fatal` before them returns without that cleanup, so the `claude-proxy --config <tmp>/profile.json`
child keeps running after `go test` exits. On 2026-12-15 two such processes from
`$TMPDIR/TestManagedRunReusesManualServer*/` were still alive on the maintainer's machine, holding their
listeners. Fix: register the stop with `t.Cleanup` right after `startManual` (and the client the same way).
