// Package e2e holds the end-to-end test suite of index-watcher. The tests
// carry the build tag "e2e", need Linux and root (fanotify, mounts, users)
// and are meant to run in a privileged container: see run.sh or `make e2e`.
//
//	go test -tags e2e -count=1 -v ./test/e2e/
package e2e
