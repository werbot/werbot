package db

import (
	"net"
	"time"
)

// lostHost is after how long a connection ends on which the host of the database does not
// answer. A connection that only waits for notifications (pgnotify) notices a lost host
// in no other way.
const lostHost = 25 * time.Second

// dialer opens the connections of the pools and of those who copy their configuration.
// Keepalive ends a quiet connection after lostHost, userTimeout one that has sent something.
func dialer(connectTimeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout:         connectTimeout,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: lostHost - 15*time.Second, Interval: 5 * time.Second, Count: 3},
		Control:         userTimeout,
	}
}
