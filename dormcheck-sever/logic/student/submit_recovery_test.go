package student

import (
	"dormcheck/external/schoollogin"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func cookieList(value string) []*http.Cookie {
	return []*http.Cookie{{Name: "ct_vali", Value: value}}
}

func TestSubmitWithSessionRecoverySuccessDoesNotRefresh(t *testing.T) {
	refreshCalls := 0
	submitCalls := 0
	ok, msg, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func(cookies []*http.Cookie) signSubmitResult {
			submitCalls++
			return signSubmitResult{isOK: true}
		},
		func(string) ([]*http.Cookie, error) {
			refreshCalls++
			return nil, nil
		},
		func(time.Duration) { t.Fatal("unexpected retry wait") },
	)
	if err != nil || !ok || msg != "" {
		t.Fatalf("unexpected result: ok=%v msg=%q err=%v", ok, msg, err)
	}
	if submitCalls != 1 || refreshCalls != 0 {
		t.Fatalf("submit=%d refresh=%d, want 1 and 0", submitCalls, refreshCalls)
	}
}

func TestSubmitWithSessionRecoveryReauthenticatesAndRetries(t *testing.T) {
	refreshCalls := 0
	submitCalls := 0
	var refreshedStale string
	ok, _, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func(cookies []*http.Cookie) signSubmitResult {
			submitCalls++
			if len(cookies) != 1 {
				t.Fatalf("expected one cookie, got %d", len(cookies))
			}
			if cookies[0].Value == "old" {
				return signSubmitResult{err: fmt.Errorf("%w（HTTP 302）", schoollogin.ErrSessionExpired)}
			}
			if cookies[0].Value != "fresh" {
				t.Fatalf("unexpected cookie %q", cookies[0].Value)
			}
			return signSubmitResult{isOK: true, msg: "ok"}
		},
		func(stale string) ([]*http.Cookie, error) {
			refreshCalls++
			refreshedStale = stale
			return cookieList("fresh"), nil
		},
		func(time.Duration) { t.Fatal("unexpected retry wait") },
	)
	if err != nil || !ok {
		t.Fatalf("unexpected result: ok=%v err=%v", ok, err)
	}
	if submitCalls != 2 || refreshCalls != 1 {
		t.Fatalf("submit=%d refresh=%d, want 2 and 1", submitCalls, refreshCalls)
	}
	if refreshedStale != "ct_vali=old" {
		t.Fatalf("stale cookie passed to refresh = %q", refreshedStale)
	}
}

func TestSubmitWithSessionRecoveryReportsRefreshFailure(t *testing.T) {
	ok, _, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func([]*http.Cookie) signSubmitResult {
			return signSubmitResult{err: fmt.Errorf("%w（HTTP 302）", schoollogin.ErrSessionExpired)}
		},
		func(string) ([]*http.Cookie, error) {
			return nil, errors.New("验证码识别失败")
		},
		func(time.Duration) { t.Fatal("unexpected retry wait") },
	)
	if ok || err == nil {
		t.Fatalf("expected failure, got ok=%v err=%v", ok, err)
	}
	if !errors.Is(err, schoollogin.ErrSessionExpired) {
		t.Fatalf("error lost session sentinel: %v", err)
	}
	if !strings.Contains(err.Error(), "验证码识别失败") {
		t.Fatalf("error lost refresh reason: %v", err)
	}
}

func TestSubmitWithSessionRecoveryRefreshesOnlyOnce(t *testing.T) {
	refreshCalls := 0
	submitCalls := 0
	ok, _, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func([]*http.Cookie) signSubmitResult {
			submitCalls++
			return signSubmitResult{err: schoollogin.ErrSessionExpired}
		},
		func(string) ([]*http.Cookie, error) {
			refreshCalls++
			return cookieList("fresh"), nil
		},
		func(time.Duration) { t.Fatal("unexpected retry wait") },
	)
	if ok || err == nil {
		t.Fatalf("expected failure, got ok=%v err=%v", ok, err)
	}
	if submitCalls != 2 || refreshCalls != 1 {
		t.Fatalf("submit=%d refresh=%d, want 2 and 1", submitCalls, refreshCalls)
	}
}

func TestSubmitWithSessionRecoveryRecognizesSessionMessage(t *testing.T) {
	ok, _, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func(cookies []*http.Cookie) signSubmitResult {
			if cookies[0].Value == "old" {
				return signSubmitResult{isOK: false, msg: "登录已过期，请重新登录"}
			}
			return signSubmitResult{isOK: true}
		},
		func(string) ([]*http.Cookie, error) {
			return cookieList("fresh"), nil
		},
		func(time.Duration) { t.Fatal("unexpected retry wait") },
	)
	if err != nil || !ok {
		t.Fatalf("unexpected result: ok=%v err=%v", ok, err)
	}
}

func TestSubmitWithSessionRecoveryRetriesTemporaryFailures(t *testing.T) {
	attempts := 0
	var waits []time.Duration
	ok, _, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func([]*http.Cookie) signSubmitResult {
			attempts++
			if attempts < 3 {
				return signSubmitResult{retryable: true, err: fmt.Errorf("%w（HTTP 503）", schoollogin.ErrPlatformTemporary)}
			}
			return signSubmitResult{isOK: true}
		},
		func(string) ([]*http.Cookie, error) {
			t.Fatal("temporary failure must not trigger login")
			return nil, nil
		},
		func(delay time.Duration) { waits = append(waits, delay) },
	)
	if err != nil || !ok {
		t.Fatalf("unexpected result: ok=%v err=%v", ok, err)
	}
	if attempts != 3 {
		t.Fatalf("attempts=%d, want 3", attempts)
	}
	if len(waits) != 2 || waits[0] != signRetryDelays[0] || waits[1] != signRetryDelays[1] {
		t.Fatalf("unexpected waits: %v", waits)
	}
}

func TestSubmitWithSessionRecoveryStopsAfterRetryLimit(t *testing.T) {
	attempts := 0
	waits := 0
	ok, _, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func([]*http.Cookie) signSubmitResult {
			attempts++
			return signSubmitResult{retryable: true, err: errors.New("network down")}
		},
		nil,
		func(time.Duration) { waits++ },
	)
	if ok || err == nil {
		t.Fatalf("expected failure, got ok=%v err=%v", ok, err)
	}
	if attempts != len(signRetryDelays)+1 {
		t.Fatalf("attempts=%d, want %d", attempts, len(signRetryDelays)+1)
	}
	if waits != len(signRetryDelays) {
		t.Fatalf("waits=%d, want %d", waits, len(signRetryDelays))
	}
}

func TestSubmitWithSessionRecoveryDoesNotRefreshBusinessFailure(t *testing.T) {
	refreshCalls := 0
	ok, msg, err := submitWithSessionRecovery("20240001", cookieList("old"), "ct_vali=old",
		func([]*http.Cookie) signSubmitResult {
			return signSubmitResult{isOK: false, msg: "当前不在签到时间范围"}
		},
		func(string) ([]*http.Cookie, error) {
			refreshCalls++
			return nil, nil
		},
		func(time.Duration) { t.Fatal("unexpected retry wait") },
	)
	if err != nil || ok || msg != "当前不在签到时间范围" {
		t.Fatalf("unexpected result: ok=%v msg=%q err=%v", ok, msg, err)
	}
	if refreshCalls != 0 {
		t.Fatalf("refreshCalls=%d, want 0", refreshCalls)
	}
}

func TestIsSessionExpiredMessage(t *testing.T) {
	if !isSessionExpiredMessage("登录已过期，请重新登录") {
		t.Fatal("expected login expiry message to be detected")
	}
	if isSessionExpiredMessage("该活动已经签到成功") || isSessionExpiredMessage("活动已过期") {
		t.Fatal("ordinary business messages must not look like session expiry")
	}
}
