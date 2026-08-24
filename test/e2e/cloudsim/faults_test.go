package cloudsim

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

// TestFaults drives each condition and state through the control API and
// sees S3 answer as S3 does: one account faulty, the other untouched.
func TestFaults(t *testing.T) {
	b := start(t, Group{Kind: KindS3, Count: 2})
	a := b.account("s3-1")
	c, other := b.minio("s3-1"), b.minio("s3-2")
	data := bytes.Repeat([]byte("0123456789abcdef"), 32<<10) // 512 KiB
	if _, err := c.PutObject(ctx, a.Bucket, "big", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	presigned, err := c.PresignedGetObject(ctx, a.Bucket, "big", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	// raw fetches the object through a presigned URL, to see the answer
	// as sent.
	raw := func(timeout time.Duration) (*http.Response, []byte, error) {
		hc := &http.Client{Timeout: timeout}
		resp, err := hc.Get(presigned.String())
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return resp, body, err
	}
	code := func(err error) string { return minio.ToErrorResponse(err).Code }
	stat := func() error {
		_, err := c.StatObject(ctx, a.Bucket, "big", minio.StatObjectOptions{})
		return err
	}
	untouched := func() {
		t.Helper()
		if _, err := other.ListBuckets(ctx); err != nil {
			t.Errorf("the other account: %v", err)
		}
	}
	clear := func() { b.ctl("DELETE", "/accounts/s3-1/conditions", "", 200) }

	t.Run("errors", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"errors":1}`, 200)
		resp, body, err := raw(10 * time.Second)
		if err != nil || resp.StatusCode != 500 || !bytes.Contains(body, []byte("<Code>InternalError</Code>")) {
			t.Errorf("an error: %v %s %v", resp, body, err)
		}
		untouched()
	})
	t.Run("throttle", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"throttle":1,"retry_after":"2s"}`, 200)
		resp, body, err := raw(10 * time.Second)
		if err != nil || resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "2" || !bytes.Contains(body, []byte("<Code>SlowDown</Code>")) {
			t.Errorf("throttled: %v %s %v", resp, body, err)
		}
	})
	t.Run("rpm", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"rpm":2}`, 200)
		for i := range 2 {
			if err := stat(); err != nil {
				t.Fatalf("request %d of the minute's 2: %v", i+1, err)
			}
		}
		if resp, body, err := raw(10 * time.Second); err != nil || resp.StatusCode != 503 || !bytes.Contains(body, []byte("<Code>SlowDown</Code>")) {
			t.Errorf("the third: %v %s %v", resp, body, err)
		}
		untouched()
	})
	t.Run("quota", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"quota":"600KiB"}`, 200)
		_, err := c.PutObject(ctx, a.Bucket, "more", bytes.NewReader(data[:200<<10]), 200<<10, minio.PutObjectOptions{})
		if code(err) != "XMinioStorageFull" {
			t.Errorf("a write past the quota: %v", err)
		}
		if _, err := c.PutObject(ctx, a.Bucket, "small", bytes.NewReader(data[:1000]), 1000, minio.PutObjectOptions{}); err != nil {
			t.Errorf("a write within it: %v", err)
		}
		if err := stat(); err != nil {
			t.Errorf("a read: %v", err)
		}
	})
	t.Run("outage", func(t *testing.T) {
		defer b.ctl("DELETE", "/accounts/s3-1/outage", "", 200)
		b.ctl("PUT", "/accounts/s3-1/outage", `{"for":"1m","mode":"error"}`, 200)
		if err := stat(); minio.ToErrorResponse(err).StatusCode != 503 {
			t.Errorf("an outage answering errors: %v", err)
		}
		if r := b.report("s3-1"); r.Outage == nil || r.Outage.Mode != OutageError {
			t.Errorf("reported outage = %+v", r.Outage)
		}
		b.ctl("PUT", "/accounts/s3-1/outage", `{"for":"1m"}`, 200)
		if _, _, err := raw(10 * time.Second); err == nil {
			t.Error("an outage refusing connections answered")
		}
		b.ctl("PUT", "/accounts/s3-1/outage", `{"for":"1m","mode":"hang"}`, 200)
		if _, _, err := raw(300 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "Timeout") {
			t.Errorf("a hanging outage: %v", err)
		}
		untouched()
		b.ctl("DELETE", "/accounts/s3-1/outage", "", 200)
		if err := stat(); err != nil {
			t.Errorf("after the outage: %v", err)
		}
		b.ctl("PUT", "/accounts/s3-1/outage", `{"for":"300ms","mode":"error"}`, 200)
		time.Sleep(400 * time.Millisecond)
		if err := stat(); err != nil {
			t.Errorf("after an outage that ended by itself: %v", err)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		defer b.ctl("DELETE", "/accounts/s3-1/revoked", "", 200)
		b.ctl("PUT", "/accounts/s3-1/revoked", "", 200)
		if err := stat(); minio.ToErrorResponse(err).StatusCode != 403 {
			t.Errorf("revoked: %v", err)
		}
		resp, body, _ := raw(10 * time.Second)
		if resp == nil || !bytes.Contains(body, []byte("InvalidAccessKeyId")) {
			t.Errorf("revoked, as sent: %v %s", resp, body)
		}
		untouched()
		b.ctl("DELETE", "/accounts/s3-1/revoked", "", 200)
		if err := stat(); err != nil {
			t.Errorf("restored: %v", err)
		}
	})
	t.Run("resets", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"resets":1}`, 200)
		resp, body, err := raw(10 * time.Second)
		if err == nil {
			t.Errorf("a download that should break halfway: %v, %d bytes", resp.Status, len(body))
		} else if len(body) == 0 || len(body) >= len(data) {
			t.Logf("broken after %d bytes: %v", len(body), err)
		}
		_, err = c.PutObject(ctx, a.Bucket, "upload", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{})
		if err == nil {
			t.Error("an upload that should break halfway went through")
		}
	})
	t.Run("hangs", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"hangs":1}`, 200)
		if _, _, err := raw(300 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "Timeout") {
			t.Errorf("a hanging request: %v", err)
		}
	})
	t.Run("bandwidth", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"down":"256KiB"}`, 200)
		begin := time.Now()
		resp, body, err := raw(30 * time.Second)
		took := time.Since(begin)
		if err != nil || resp.StatusCode != 200 || !bytes.Equal(body, data) {
			t.Fatalf("a slow download: %v, %d bytes, %v", resp, len(body), err)
		}
		// 512 KiB at 256 KiB/s, a 32 KiB burst aside: nearly 2 s.
		if took < 1500*time.Millisecond || took > 5*time.Second {
			t.Errorf("512 KiB at 256 KiB/s took %v", took)
		}
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"down":0,"up":"256KiB"}`, 200)
		begin = time.Now()
		if _, err := c.PutObject(ctx, a.Bucket, "up", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begin); took < 1500*time.Millisecond {
			t.Errorf("512 KiB up at 256 KiB/s took %v", took)
		}
	})
	t.Run("latency", func(t *testing.T) {
		defer clear()
		b.ctl("PATCH", "/accounts/s3-1/conditions", `{"latency":"200ms","jitter":"50ms"}`, 200)
		begin := time.Now()
		stat()
		if took := time.Since(begin); took < 150*time.Millisecond || took > 2*time.Second {
			t.Errorf("200±50 ms took %v", took)
		}
	})

	r := b.report("s3-1")
	for _, f := range []string{"error", "throttle", "quota", "outage", "revoked", "reset", "hang"} {
		if r.Counters.Faults[f] == 0 {
			t.Errorf("no %s counted: %v", f, r.Counters.Faults)
		}
	}
	if r := b.report("s3-2"); len(r.Counters.Faults) != 0 {
		t.Errorf("the other account's faults: %v", r.Counters.Faults)
	}
}

func TestConditionsValidate(t *testing.T) {
	for _, c := range []Conditions{{Errors: 1.5}, {Throttle: -0.1}, {Errors: 0.6, Hangs: 0.6}, {RPM: -1}} {
		if err := c.Validate(); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if err := (Conditions{Errors: 0.2, Throttle: 0.3, Hangs: 0.1, Resets: 0.9}).Validate(); err != nil {
		t.Error(err)
	}
	for range 100 {
		if d := (Conditions{Latency: Duration(10 * time.Millisecond), Jitter: Duration(20 * time.Millisecond)}).delay(); d < 0 || d > 30*time.Millisecond {
			t.Fatalf("delay %v", d)
		}
	}
}
