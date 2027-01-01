// SPDX-License-Identifier: AGPL-3.0-only

package pgdb_test

import (
	"syscall"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

func TestBothEndsGiveUpAPeerThatDoesNotAnswer(t *testing.T) {
	conn, err := pgtest.Pool(t).Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for setting, want := range map[string]string{
		"tcp_keepalives_idle": "10", "tcp_keepalives_interval": "5", "tcp_keepalives_count": "3", "tcp_user_timeout": "25000",
	} {
		var got string
		if err := conn.QueryRow(t.Context(), "SHOW "+setting).Scan(&got); err != nil || got != want {
			t.Errorf("the database's %s = %q, %v, want %s", setting, got, err, want)
		}
	}
	raw, err := conn.Conn().PgConn().Conn().(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	const userTimeout = 18
	for option, want := range map[int]int{syscall.TCP_KEEPIDLE: 10, syscall.TCP_KEEPINTVL: 5, syscall.TCP_KEEPCNT: 3, userTimeout: 25000} {
		var got int
		cerr := raw.Control(func(fd uintptr) { got, err = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, option) })
		if cerr != nil || err != nil || got != want {
			t.Errorf("option %d of our end = %d, %v, %v, want %d", option, got, cerr, err, want)
		}
	}
}
