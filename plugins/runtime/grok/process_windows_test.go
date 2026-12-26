package main

import "testing"

func requireUnixFixture(t testing.TB) {
	t.Helper()
	t.Skip("this fixture uses a Unix shell script and process signals")
}

func fakeProcessGone(int) bool { return false }
