package s3

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func policyOf(statements ...string) string {
	return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
}

func setPolicy(c *s3.Client, bucket, doc string) error {
	_, err := c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(bucket), Policy: aws.String(doc)})
	return err
}

func dropPolicy(c *s3.Client, bucket string) error {
	_, err := c.DeleteBucketPolicy(ctx, &s3.DeleteBucketPolicyInput{Bucket: aws.String(bucket)})
	return err
}

// unsigned makes a request with no key, as anyone on the network could;
// it returns the status and the body.
func (e *env) unsigned(method, path string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, method, e.url+path, strings.NewReader(""))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

// TestBucketPolicy: a bucket's maker sets its policy, which names users by
// ARN; a statement that denies takes away, even by the client's address;
// one that allows can open what S3's ACLs keep from a share's readers --
// its tags -- but gives nobody more than their share does; the maker can
// always change it back (ADR-0076).
func TestBucketPolicy(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()
	if _, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"public/index.html", "private/a.txt"} {
		if _, err := put(t, a, "site", k, "hello"); err != nil {
			t.Fatal(err)
		}
	}
	_, err := a.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("site")})
	want(t, "read before", err, "NoSuchBucketPolicy")

	noDeletes := policyOf(`{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::tritondrive:user/alice"},"Action":"s3:DeleteObject","Resource":"arn:aws:s3:::site/*"}`)
	want(t, "alice denies herself deletes", setPolicy(a, "site", noDeletes), "ok")
	got, err := a.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("site")})
	if err != nil || aws.ToString(got.Policy) != noDeletes {
		t.Errorf("read = %v, %v", aws.ToString(got.Policy), err)
	}
	_, err = a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("site"), Key: aws.String("private/a.txt")})
	want(t, "a delete", err, "AccessDenied")
	if _, err := put(t, a, "site", "private/b.txt", "b"); err != nil {
		t.Errorf("a write: %v", err)
	}

	for what, doc := range map[string]string{
		"a user who isn't": policyOf(`{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::tritondrive:user/mallory"},"Action":"s3:*","Resource":"arn:aws:s3:::site/*"}`),
		"an access key":    policyOf(`{"Effect":"Deny","Principal":{"AWS":"BOBKEY"},"Action":"s3:*","Resource":"arn:aws:s3:::site/*"}`),
		"another bucket":   policyOf(`{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::docs/*"}`),
		"not JSON":         "Deny all",
	} {
		want(t, what, setPolicy(a, "site", doc), "MalformedPolicy")
	}
	want(t, "bob, who only reads docs", setPolicy(b, "docs", noDeletes), "AccessDenied")

	// Allowing bob what his share gives but S3's ACLs don't: reading tags.
	if _, err := put(t, a, "docs", "tagged.txt", "t", func(in *s3.PutObjectInput) { in.Tagging = aws.String("kind=report") }); err != nil {
		t.Fatal(err)
	}
	tags := func() error {
		_, err := b.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("tagged.txt")})
		return err
	}
	want(t, "bob reads tags", tags(), "AccessDenied")
	readTagsToo := policyOf(`{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::tritondrive:user/bob"},"Action":"s3:GetObjectTagging","Resource":"arn:aws:s3:::docs/*"}`)
	want(t, "alice lets bob read docs' tags", setPolicy(a, "docs", readTagsToo), "ok")
	want(t, "bob reads tags then", tags(), "ok")
	_, err = b.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("tagged.txt"),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("kind"), Value: aws.String("x")}}}})
	want(t, "bob writes tags", err, "AccessDenied")

	// Allowing bob gives him nothing: site isn't his share.
	bobToo := policyOf(`{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::tritondrive:user/bob"]},"Action":"s3:*","Resource":["arn:aws:s3:::site","arn:aws:s3:::site/*"]}`)
	want(t, "alice allows bob", setPolicy(a, "site", bobToo), "ok")
	_, _, err = get(t, b, "site", "public/index.html")
	want(t, "bob reads", err, "NoSuchBucket")

	// Only from 10.0.0.0/8: these requests come from 127.0.0.1.
	elsewhere := policyOf(`{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":["arn:aws:s3:::site","arn:aws:s3:::site/*"],
		"Condition":{"NotIpAddress":{"aws:SourceIp":"10.0.0.0/8"}}}`)
	want(t, "alice limits it to a network", setPolicy(a, "site", elsewhere), "ok")
	_, _, err = get(t, a, "site", "public/index.html")
	want(t, "a read from elsewhere", err, "AccessDenied")
	want(t, "the maker removes it all the same", dropPolicy(a, "site"), "ok")
	if body, _, err := get(t, a, "site", "public/index.html"); err != nil || body != "hello" {
		t.Errorf("read after = %q, %v", body, err)
	}
	_, err = a.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("site")})
	want(t, "read after", err, "NoSuchBucketPolicy")
}

// TestPublicBucket: a policy lets anyone read a bucket without a key, only
// while public buckets are on, and only reading; it reads as who set the
// policy (ADR-0076).
func TestPublicBucket(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	if _, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"public/index.html", "private/a.txt"} {
		if _, err := put(t, a, "site", k, "hello"); err != nil {
			t.Fatal(err)
		}
	}
	readable := policyOf(`{"Effect":"Allow","Principal":"*","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::site/public/*"}`)
	err := setPolicy(a, "site", readable)
	want(t, "public while off", err, "AccessDenied")
	if err == nil || !strings.Contains(err.Error(), "Public buckets are off") {
		t.Errorf("the refusal: %v", err)
	}
	if status, _ := e.unsigned("GET", "/site/public/index.html"); status != http.StatusForbidden {
		t.Errorf("unsigned read before = %d", status)
	}

	e.dir.setPublic(true)
	for what, doc := range map[string]string{
		"writes":     policyOf(`{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::site/*"}`),
		"everything": policyOf(`{"Effect":"Allow","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::site/*"}`),
	} {
		want(t, "public "+what, setPolicy(a, "site", doc), "MalformedPolicy")
	}
	want(t, "public reads", setPolicy(a, "site", readable), "ok")
	if st, err := a.GetBucketPolicyStatus(ctx, &s3.GetBucketPolicyStatusInput{Bucket: aws.String("site")}); err != nil ||
		st.PolicyStatus == nil || !aws.ToBool(st.PolicyStatus.IsPublic) {
		t.Errorf("policy status = %+v, %v", st, err)
	}
	if status, body := e.unsigned("GET", "/site/public/index.html"); status != http.StatusOK || body != "hello" {
		t.Errorf("unsigned read = %d %q", status, body)
	}
	if status, _ := e.unsigned("HEAD", "/site/public/index.html"); status != http.StatusOK {
		t.Errorf("unsigned head = %d", status)
	}
	for _, r := range []struct{ method, path string }{
		{"GET", "/site/private/a.txt"}, {"GET", "/site"}, {"PUT", "/site/public/new.html"},
		{"DELETE", "/site/public/index.html"}, {"GET", "/docs/a.txt"}, {"GET", "/"},
	} {
		if status, _ := e.unsigned(r.method, r.path); status < 400 {
			t.Errorf("unsigned %s %s = %d", r.method, r.path, status)
		}
	}
	if _, _, err := get(t, a, "site", "public/index.html"); err != nil {
		t.Errorf("alice's own read: %v", err)
	}

	// Listing too, when the policy says.
	listable := policyOf(`{"Effect":"Allow","Principal":"*","Action":["s3:GetObject","s3:ListBucket"],"Resource":["arn:aws:s3:::site","arn:aws:s3:::site/*"]}`)
	want(t, "public listing", setPolicy(a, "site", listable), "ok")
	if status, body := e.unsigned("GET", "/site?list-type=2"); status != http.StatusOK || !strings.Contains(body, "public/index.html") {
		t.Errorf("unsigned list = %d %q", status, body)
	}
	if status, _ := e.unsigned("GET", "/site/private/a.txt"); status != http.StatusOK {
		t.Errorf("unsigned read of the rest = %d", status)
	}

	e.dir.setPublic(false)
	if status, _ := e.unsigned("GET", "/site/public/index.html"); status != http.StatusForbidden {
		t.Errorf("unsigned read once off = %d", status)
	}
}
