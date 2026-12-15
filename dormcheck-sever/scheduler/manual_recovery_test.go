package scheduler

import (
	"dormcheck/database"
	"testing"
	"time"
)

func TestCookieRecoveryOnlyIncludesTodaysUnsuccessfulAccounts(t *testing.T) {
	zone := time.FixedZone("CST", 8*60*60)
	day := time.Date(2026, 12, 15, 0, 0, 0, 0, zone)
	yesterday := day.Add(-time.Hour)
	today := day.Add(9 * time.Hour)
	tomorrow := day.AddDate(0, 0, 1)
	cases := []struct {
		name    string
		student database.Student
		want    bool
	}{
		{"AI or network failure today", database.Student{LastLogin: yesterday, CookieRefreshFailedAt: &today}, true},
		{"legacy credential failure today", database.Student{LastLogin: yesterday, AuthLastFailureAt: &today}, true},
		{"never attempted today", database.Student{LastLogin: yesterday}, false},
		{"failure yesterday", database.Student{LastLogin: yesterday.Add(-time.Hour), CookieRefreshFailedAt: &yesterday}, false},
		{"already succeeded today", database.Student{LastLogin: today, CookieRefreshFailedAt: &today}, false},
		{"successful binding at midnight", database.Student{LastLogin: day, AuthLastFailureAt: &today}, false},
		{"locked account", database.Student{LastLogin: yesterday, CookieRefreshFailedAt: &today, AuthStatus: "locked"}, false},
		{"unlocked abnormal account", database.Student{LastLogin: yesterday, CookieRefreshFailedAt: &today, AuthStatus: "invalid"}, true},
		{"failure at day boundary", database.Student{LastLogin: yesterday, CookieRefreshFailedAt: &day}, true},
		{"failure belongs to tomorrow", database.Student{LastLogin: yesterday, CookieRefreshFailedAt: &tomorrow}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := eligibleForCookieRecovery(tc.student, day); got != tc.want {
				t.Fatalf("eligibility = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCookieRecoverySpreadsRequestsWithoutCatchUpBursts(t *testing.T) {
	for _, count := range []int{1, 2, 60, 600} {
		interval := time.Hour / time.Duration(count)
		var elapsed time.Duration
		starts := make([]time.Duration, 0, count)
		paceCookieRecovery(count, interval, func(index int) {
			if index != len(starts) {
				t.Fatalf("student was dispatched twice or out of order")
			}
			starts = append(starts, elapsed)
		}, func(delay time.Duration) { elapsed += delay })
		if len(starts) != count || starts[0] != 0 || elapsed >= time.Hour {
			t.Fatalf("count %d: unexpected dispatch window %v", count, starts)
		}
		for i := 1; i < len(starts); i++ {
			if starts[i]-starts[i-1] < interval {
				t.Fatalf("count %d: requests were bunched together", count)
			}
		}
	}
	// A busy worker pool may delay dispatch. The next account must still wait
	// its full gap instead of catching up with a burst of overdue requests.
	var elapsed time.Duration
	var starts []time.Duration
	paceCookieRecovery(3, 20*time.Minute, func(index int) {
		starts = append(starts, elapsed)
		if index == 0 {
			elapsed += 25 * time.Minute
		}
	}, func(delay time.Duration) { elapsed += delay })
	if starts[1] < 45*time.Minute || starts[2]-starts[1] < 20*time.Minute {
		t.Fatalf("slow dispatch caused a catch-up burst: %v", starts)
	}
}
