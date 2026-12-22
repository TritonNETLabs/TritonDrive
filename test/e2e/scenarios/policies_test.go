package scenarios

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// S3 bucket policies and public buckets (ADR-0076), with the AWS CLI and
// with requests that have no key.

// as is the bucket as another user's clients see it.
func (b s3Bucket) as(u *runner.Bench) s3Bucket {
	b.u = u.OnShare(b.name)
	return b
}

// access changes who may use the bucket, as the Shares page does.
func (b s3Bucket) access(who ...map[string]any) {
	b.r.T.Helper()
	if err := b.r.B.API(b.r.Ctx, "PUT", "/api/shares/"+b.name, map[string]any{"volume": b.r.B.Creds.Volume, "path": path.Join(bucketFolder, b.name),
		"smb_no_caching": true, "access": who}, nil); err != nil {
		b.r.Fatalf("changing who may use the bucket: %v", err)
	}
}

func mayUse(u *runner.Bench, write bool) map[string]any {
	return map[string]any{"user": u.Creds.User, "writable": write}
}

// policy is a bucket policy of some statements.
func policy(statements ...string) string {
	return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
}

// arn names a user in a policy.
func arn(u *runner.Bench) string {
	return `{"AWS":"arn:aws:iam::tritondrive:user/` + u.Creds.User + `"}`
}

func (b s3Bucket) setPolicy(doc string) error {
	return b.run("put-bucket-policy", "--policy", "file://"+b.r.LocalFile("policy.json", []byte(doc)))
}

// flags checks what the Shares page says of the bucket's policy.
func (b s3Bucket) flags(when string, policy, public bool) {
	b.r.T.Helper()
	if sh, ok, err := b.r.B.BucketShare(b.r.Ctx, b.name); err != nil || !ok || sh.Policy != policy || sh.Public != public {
		b.r.Errorf("the Shares page %s: a policy %v, public %v (%v), want %v and %v", when, sh.Policy, sh.Public, err, policy, public)
	}
}

// read reads an object, for whether it may be read.
func (b s3Bucket) read(key string) error {
	return b.run("get-object", "--key", key, filepath.Join(b.r.T.TempDir(), "object"))
}

// TestSmokeS3BucketPolicy: a bucket has a maker, another writer and a
// reader. Its maker sets its policy, and no one else; one that names
// nobody, or another bucket, is refused. A policy takes away: the writer's
// deletes, one by one or many at once; a folder from everyone, by a
// presigned address and by copying too; everything from outside a network
// or without HTTPS -- and the maker can still remove it. One that allows
// gives a reader the tags S3 keeps from them, but never more than the
// share does: no writing, and nothing to a user without it. The policy is
// S3's alone: WebDAV goes by the share. It stays through a change on the
// Shares page, and once removed all is as before.
func TestSmokeS3BucketPolicy(t *testing.T) {
	r := bench.Start(t, "smoke", "s3", "bucket policy")
	ctx := r.Ctx
	since := "&since=" + url.QueryEscape(time.Now().UTC().Add(-time.Second).Format(time.RFC3339))
	b := newBucket(r, "policed", "policy-maker")
	writer, reader, outsider := b.as(s3User(r, "policy-writer")), b.as(s3User(r, "policy-reader")), b.as(s3User(r, "policy-outsider"))
	everyone := []map[string]any{mayUse(b.u, true), mayUse(writer.u, true), mayUse(reader.u, false)}
	b.access(everyone...)
	const open, private = "docs/open.txt", "private/secret.txt"
	const all = `"Resource":["arn:aws:s3:::policed","arn:aws:s3:::policed/*"]`
	data := random(50 << 10)
	for _, key := range []string{open, private, "one.txt", "two.txt", "three.txt"} {
		b.put(key, data, "--tagging", "kind=report")
	}
	set := func(what, doc string) {
		t.Helper()
		if err := b.setPolicy(doc); err != nil {
			r.Fatalf("setting a policy that %s: %v", what, err)
		}
	}

	// Who sets one, and what is refused.
	noDeletes := policy(`{"Effect":"Deny","Principal":` + arn(writer.u) + `,"Action":"s3:DeleteObject","Resource":"arn:aws:s3:::policed/*"}`)
	wantS3(r, "another writer setting the policy", writer.setPolicy(noDeletes), "AccessDenied")
	for what, doc := range map[string]string{
		"naming a user who isn't there": policy(`{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::tritondrive:user/nobody-here"},"Action":"s3:*",` + all + `}`),
		"naming an access key":          policy(`{"Effect":"Deny","Principal":{"AWS":"` + writer.u.Creds.S3AccessKey + `"},"Action":"s3:*",` + all + `}`),
		"for another bucket":            policy(`{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::` + r.B.Creds.Share + `/*"}`),
	} {
		wantS3(r, "a policy "+what, b.setPolicy(doc), "MalformedPolicy")
	}
	wantS3(r, "the policy before any is set", b.run("get-bucket-policy"), "NoSuchBucketPolicy")
	b.flags("before a policy is set", false, false)

	// One user, one action.
	set("keeps the writer from deleting", noDeletes)
	b.flags("with a policy", true, false)
	var got struct{ Policy string }
	if err := b.ask(&got, "get-bucket-policy"); err != nil || got.Policy != noDeletes {
		r.Errorf("the policy read back: %q %v, want %q", got.Policy, err, noDeletes)
	}
	wantS3(r, "the writer deleting", writer.run("delete-object", "--key", "one.txt"), "AccessDenied")
	writer.run("delete-objects", "--delete", `{"Objects":[{"Key":"one.txt"},{"Key":"two.txt"}]}`) // refused whole, or key by key
	b.wantObject("after the writer tried to delete it", "one.txt", data)
	b.wantObject("after the writer tried to delete it with others", "two.txt", data)
	writer.put("written.txt", data)
	wantS3(r, "the maker deleting", b.run("delete-object", "--key", "two.txt"), "")
	wantS3(r, "a removed object", b.read("two.txt"), "NoSuchKey")
	if err := writer.u.WebDAVHand().Remove(ctx, "three.txt"); err != nil {
		r.Errorf("the writer deleting over WebDAV, which has no policies: %v", err)
	}

	// Everyone, a folder.
	signed, err := b.u.AWS(ctx, t, "s3", "presign", "s3://policed/"+private, "--expires-in", "300")
	if err != nil {
		r.Fatalf("presigning an address: %v", err)
	}
	page := r.B.Page("https://app.example")
	if code, _, body, err := page.Get(ctx, signed); err != nil || code != http.StatusOK || !bytes.Equal(body, data) {
		r.Errorf("the presigned address before the policy: %d, %d bytes, %v, want the object", code, len(body), err)
	}
	set("closes a folder", policy(`{"Effect":"Deny","Principal":{"AWS":"tritondrive"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::policed/private/*"}`))
	for who, u := range map[string]s3Bucket{"the maker": b, "the writer": writer, "the reader": reader} {
		wantS3(r, who+" reading the closed folder", u.read(private), "AccessDenied")
		wantS3(r, who+" reading beside it", u.read(open), "")
	}
	if code, _, _, err := page.Get(ctx, signed); err != nil || code != http.StatusForbidden {
		r.Errorf("the presigned address once the folder is closed: %d %v, want 403", code, err)
	}
	wantS3(r, "the writer copying out of the closed folder", writer.run("copy-object", "--key", "copied.txt", "--copy-source", "policed/"+private), "AccessDenied")

	// By where a request comes from, and how.
	from := func(network string) string {
		return policy(`{"Effect":"Deny","Principal":"*","Action":"s3:*",` + all + `,"Condition":{"NotIpAddress":{"aws:SourceIp":"` + network + `"}}}`)
	}
	set("keeps out other networks", from("203.0.113.0/24"))
	wantS3(r, "the maker reading from another network", b.read(open), "AccessDenied")
	wantS3(r, "the writer writing from another network", writer.run("put-object", "--key", "written.txt"), "AccessDenied")
	set("lets the bench network in", from(r.B.Subnet))
	wantS3(r, "the maker reading from the network let in", b.read(open), "")
	set("needs HTTPS", policy(`{"Effect":"Deny","Principal":"*","Action":"s3:*",`+all+`,"Condition":{"Bool":{"aws:SecureTransport":"false"}}}`))
	wantS3(r, "the maker reading without HTTPS", b.read(open), "AccessDenied")
	wantS3(r, "another writer removing the policy", writer.run("delete-bucket-policy"), "AccessDenied")
	wantS3(r, "the maker reading after that", b.read(open), "AccessDenied")
	wantS3(r, "the maker removing the policy that keeps them out", b.run("delete-bucket-policy"), "")
	wantS3(r, "the maker reading once it is removed", b.read(open), "")

	// Allowing: what S3 keeps from a reader, never what the share does.
	wantS3(r, "the reader reading tags", reader.run("get-object-tagging", "--key", open), "AccessDenied")
	set("allows the reader and the outsider everything", policy(`{"Effect":"Allow","Principal":`+arn(reader.u)+`,"Action":"s3:*",`+all+`}`,
		`{"Effect":"Allow","Principal":`+arn(outsider.u)+`,"Action":"s3:*",`+all+`}`))
	allowed := func(when string) {
		t.Helper()
		wantS3(r, "the reader reading tags "+when, reader.run("get-object-tagging", "--key", open), "")
		wantS3(r, "the reader writing "+when, reader.run("put-object", "--key", open), "AccessDenied")
		wantS3(r, "the reader deleting "+when, reader.run("delete-object", "--key", open), "AccessDenied")
		wantS3(r, "a user without the share reading "+when, outsider.read(open), "NoSuchBucket")
	}
	allowed("once allowed")
	b.access(everyone...)
	allowed("after a change on the Shares page")
	b.wantObject("after the reader tried to change it", open, data)

	// Removed.
	wantS3(r, "removing the policy", b.run("delete-bucket-policy"), "")
	wantS3(r, "the policy once removed", b.run("get-bucket-policy"), "NoSuchBucketPolicy")
	b.flags("once the policy is removed", false, false)
	wantS3(r, "the writer deleting once it is removed", writer.run("delete-object", "--key", "one.txt"), "")
	wantS3(r, "the reader reading tags once it is removed", reader.run("get-object-tagging", "--key", open), "AccessDenied")
	es, err := r.B.Audit(ctx, "area=shares&q="+url.QueryEscape("policy of bucket policed")+since)
	if log := texts(es); err != nil || len(log) != 8 || log[0] != "Removed the policy of bucket policed." || log[7] != "Set the policy of bucket policed." {
		r.Errorf("the activity log: %q %v, want the policy set, changed and removed, 8 entries", log, err)
	}
}

// TestSmokeS3PublicBucket: a bucket's policy lets anyone read a folder of
// it with no key: only once an administrator has turned public buckets on,
// and only reading. What the policy allows reads byte for byte, whole, in
// part and with the AWS CLI; the rest of the bucket, listing it, writing,
// deleting and other buckets are refused, and nothing is changed. Listing
// opens when the policy says, and what it denies stays closed. It reads as
// who set the policy: their access to the share gone, nobody reads without
// a key. The switch off stops it at once, and on again, the policy kept,
// brings it back. The activity log has each change.
func TestSmokeS3PublicBucket(t *testing.T) {
	r := bench.Start(t, "smoke", "s3", "no key")
	ctx := r.Ctx
	since := "&since=" + url.QueryEscape(time.Now().UTC().Add(-time.Second).Format(time.RFC3339))
	b := newBucket(r, "open-site", "site-maker")
	other := s3User(r, "site-colleague")
	t.Cleanup(func() { r.B.SetPublicBuckets(context.Background(), false) })
	const index, private = "public/index.html", "private/notes.txt"
	data := random(200 << 10)
	b.put(index, data)
	b.put(private, []byte("private\n"))
	reads := func(when, p string, want []byte) {
		t.Helper()
		if code, got, err := r.B.S3Unsigned(ctx, "GET", p, nil); err != nil || code != http.StatusOK || !bytes.Equal(got, want) {
			r.Errorf("reading %s with no key %s: %d, %d bytes, %v, want the %d written", p, when, code, len(got), err, len(want))
		}
	}
	refused := func(when, method, p string, body []byte) {
		t.Helper()
		if code, got, err := r.B.S3Unsigned(ctx, method, p, body); err != nil || code != http.StatusForbidden {
			r.Errorf("%s %s with no key %s: %d %q %v, want 403", method, p, when, code, got[:min(len(got), 300)], err)
		}
	}
	public := func(on bool) {
		t.Helper()
		if err := r.B.SetPublicBuckets(ctx, on); err != nil {
			r.Fatalf("turning public buckets on (%v): %v", on, err)
		}
	}

	// Off, as at first.
	readable := policy(`{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::open-site/public/*"}`)
	err := b.setPolicy(readable)
	wantS3(r, "a public policy with public buckets off", err, "AccessDenied")
	if err != nil && !strings.Contains(err.Error(), "Public buckets are off") {
		r.Errorf("the refusal doesn't say that public buckets are off: %v", err)
	}
	refused("with public buckets off", "GET", "open-site/"+index, nil)
	u, err := r.B.SignIn(ctx, b.u.Creds.User, b.u.Creds.Password)
	if err != nil {
		r.Fatalf("signing the bucket's maker in: %s", b.u.Redact(err.Error()))
	}
	if err := u.API(ctx, "PUT", "/api/settings/public-buckets", map[string]bool{"on": true}, nil); !answered(err, http.StatusForbidden, "admin_only") {
		r.Errorf("the bucket's maker turning public buckets on: %v, want 403 admin_only", err)
	}

	// On: reading only, and only what the policy says.
	public(true)
	refused("before the policy", "GET", "open-site/"+index, nil)
	for _, action := range []string{"s3:PutObject", "s3:DeleteObject", "s3:*"} {
		wantS3(r, "a policy letting anyone "+action, b.setPolicy(policy(`{"Effect":"Allow","Principal":"*","Action":"`+action+`","Resource":"arn:aws:s3:::open-site/*"}`)), "MalformedPolicy")
	}
	if err := b.setPolicy(readable); err != nil {
		r.Fatalf("letting anyone read a folder: %v", err)
	}
	b.flags("with a public policy", true, true)
	var status struct{ PolicyStatus struct{ IsPublic bool } }
	if err := b.ask(&status, "get-bucket-policy-status"); err != nil || !status.PolicyStatus.IsPublic {
		r.Errorf("the policy's status: %+v %v, want public", status, err)
	}
	reads("once public", "open-site/"+index, data)
	if code, got, err := r.B.S3Unsigned(ctx, "GET", "open-site/"+index, nil, "Range", "bytes=1000-1999"); err != nil || code != http.StatusPartialContent || !bytes.Equal(got, data[1000:2000]) {
		r.Errorf("a part of the file with no key: %d, %d bytes, %v, want 206 and the 1000 asked for", code, len(got), err)
	}
	if code, _, err := r.B.S3Unsigned(ctx, "HEAD", "open-site/"+index, nil); err != nil || code != http.StatusOK {
		r.Errorf("HEAD with no key: %d %v, want 200", code, err)
	}
	b.wantObject("with the AWS CLI and no key", index, data, "--no-sign-request")
	closed := func(when string) {
		t.Helper()
		for _, q := range []struct{ method, path, body string }{
			{"PUT", "open-site/public/new.html", "new"}, {"PUT", "open-site/" + index, "defaced"}, {"DELETE", "open-site/" + index, ""},
			{"POST", "open-site/public/new.html?uploads", ""}, {"PUT", "open-site?policy", readable}, {"DELETE", "open-site?policy", ""},
			{"DELETE", "open-site", ""}, {"GET", r.B.Creds.Share + "?list-type=2", ""}, {"GET", "", ""},
		} {
			refused(when, q.method, q.path, []byte(q.body))
		}
	}
	closed("once public")
	refused("outside the public folder", "GET", "open-site/"+private, nil)
	refused("with no listing allowed", "GET", "open-site?list-type=2", nil)
	b.wantObject("after requests with no key tried to change it", index, data)
	wantS3(r, "a file nobody could write", b.read("public/new.html"), "NoSuchKey")

	// Listing too, but not what the policy denies.
	if err := b.setPolicy(policy(`{"Effect":"Allow","Principal":"*","Action":["s3:GetObject","s3:ListBucket"],"Resource":["arn:aws:s3:::open-site","arn:aws:s3:::open-site/*"]}`,
		`{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::open-site/private/*"}`)); err != nil {
		r.Fatalf("letting anyone list the bucket: %v", err)
	}
	if code, got, err := r.B.S3Unsigned(ctx, "GET", "open-site?list-type=2", nil); err != nil || code != http.StatusOK || !strings.Contains(string(got), "<Key>"+index+"</Key>") {
		r.Errorf("listing with no key: %d %q %v, want %s in it", code, got[:min(len(got), 500)], err, index)
	}
	reads("with listing allowed", "open-site/"+index, data)
	refused("where the policy denies it", "GET", "open-site/"+private, nil)
	closed("with listing allowed")

	// As who set it: without the share, they let nobody read.
	b.access(mayUse(other, true))
	refused("with the access of who set the policy gone", "GET", "open-site/"+index, nil)
	b.access(mayUse(b.u, true))
	reads("with the access of who set the policy back", "open-site/"+index, data)

	// The switch.
	public(false)
	refused("once public buckets are off", "GET", "open-site/"+index, nil)
	refused("once public buckets are off", "GET", "open-site?list-type=2", nil)
	wantS3(r, "the maker reading with their key", b.read(index), "")
	wantS3(r, "the policy with public buckets off", b.run("get-bucket-policy"), "")
	public(true)
	reads("once public buckets are on again", "open-site/"+index, data)
	wantS3(r, "removing the policy", b.run("delete-bucket-policy"), "")
	refused("once the policy is removed", "GET", "open-site/"+index, nil)

	es, err := r.B.Audit(ctx, "area=shares"+since)
	if err != nil {
		r.Fatalf("reading the activity log: %v", err)
	}
	log := slices.DeleteFunc(texts(es), func(text string) bool {
		return !strings.Contains(text, "policy of bucket open-site") && !strings.HasPrefix(text, "Turned public buckets ")
	})
	const on = "Turned public buckets on: a bucket's policy can let anyone read it over S3, without a key."
	const opened = "Set the policy of bucket open-site: anyone can read it over S3, without a key, with site-maker's access."
	if want := []string{"Removed the policy of bucket open-site.", on, "Turned public buckets off: no bucket can be read without a key until they are on again.",
		opened, opened, on}; !slices.Equal(log, want) {
		r.Errorf("the activity log, the newest first: %q, want %q", log, want)
	}
}
