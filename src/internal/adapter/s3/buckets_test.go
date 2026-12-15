package s3

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// buckets is the test directory's buckets made over S3 (ADR-0072): each in
// /buckets of the volume, made by a user in makers and theirs alone. The
// shares docs and pub have no maker, so nobody may change them.
type buckets struct {
	bmu    sync.Mutex
	vol    *vfs.Volume
	makers map[string]bool
	made   map[string]*made
	peers  []adapter.Peer
	next   int64
	// versioning and locks are each share's versioning (ADR-0073) and
	// Object Lock (ADR-0074); alice manages docs.
	versioning map[string]string
	locks      map[string][]byte
	// lifecycles are the buckets' lifecycle rules, and ran what they last
	// did (ADR-0075).
	lifecycles map[string][]byte
	ran        map[string]adapter.LifecycleReport
	// policies are the buckets' policies, and publicOn whether they may
	// let anyone read without a key (ADR-0076).
	policies map[string]policy
	publicOn bool
}

type policy struct {
	by     string
	public bool
	doc    []byte
}

type made struct {
	maker string
	id    int64
	tags  map[string]string
	cors  []byte
}

var actors = map[string]vfs.Actor{"alice": {User: aliceID}, "bob": {User: bobID}}

// Grants adds the buckets a user made to their shares.
func (d *directory) Grants(ctx context.Context, user string) ([]adapter.Grant, error) {
	gs, err := d.Directory.Grants(ctx, user)
	if err != nil {
		return nil, err
	}
	d.bmu.Lock()
	defer d.bmu.Unlock()
	for name, m := range d.made {
		if m.maker == user {
			gs = append(gs, adapter.Grant{ID: m.id, Share: name, Volume: d.vol, Root: "/buckets/" + name, Writable: true, Actor: actors[user]})
		}
	}
	for i := range gs {
		gs[i].Versioning, gs[i].ObjectLock = d.versioning[gs[i].Share], d.locks[gs[i].Share]
	}
	return gs, nil
}

func (d *buckets) SetBucketVersioning(_ context.Context, user, name, status string) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if _, err := d.mine(user, name); err != nil && !(name == "docs" && user == "alice") {
		return err
	}
	if status == "Suspended" && d.locks[name] != nil {
		return adapter.ErrObjectLockOn
	}
	if d.versioning == nil {
		d.versioning = map[string]string{}
	}
	d.versioning[name] = status
	return nil
}

func (d *buckets) SetBucketObjectLock(_ context.Context, user, name string, config []byte) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if _, err := d.mine(user, name); err != nil && !(name == "docs" && user == "alice") {
		return err
	}
	if d.versioning[name] != "Enabled" {
		return adapter.ErrVersioningOff
	}
	if d.locks == nil {
		d.locks = map[string][]byte{}
	}
	d.locks[name] = config
	return nil
}

func (d *buckets) MakeBucket(ctx context.Context, user, name string, lock bool) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if p, ok := adapter.PeerOf(ctx); ok {
		d.peers = append(d.peers, p)
	}
	if !d.makers[user] {
		return adapter.ErrDenied
	}
	if _, ok := d.made[name]; ok || name == "docs" || name == "pub" {
		return adapter.ErrBucketExists
	}
	d.vol.MkdirAll(vfs.WithActor(ctx, vfs.System), "buckets", 0o755)
	err := d.vol.Mkdir(vfs.WithActor(ctx, vfs.Actor{User: actors[user].User, System: true}), "buckets/"+name, 0o755)
	if errors.Is(err, fs.ErrExist) {
		return adapter.ErrFolderExists
	} else if err != nil {
		return err
	}
	d.next++
	d.made[name] = &made{maker: user, id: 100 + d.next}
	if lock {
		if d.versioning == nil {
			d.versioning = map[string]string{}
		}
		if d.locks == nil {
			d.locks = map[string][]byte{}
		}
		d.versioning[name], d.locks[name] = "Enabled", []byte(`{"Enabled":true}`)
	}
	return nil
}

// mine is a bucket the user made; ErrDenied for any other.
func (d *buckets) mine(user, name string) (*made, error) {
	m, ok := d.made[name]
	if !ok || m.maker != user {
		return nil, adapter.ErrDenied
	}
	return m, nil
}

func (d *buckets) DeleteBucket(ctx context.Context, user, name string) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if _, err := d.mine(user, name); err != nil {
		return err
	}
	// As the server does: not while versions are kept (ADR-0073).
	sys := vfs.WithActor(ctx, vfs.System)
	if area, err := d.vol.KeptVersions(sys); err != nil {
		return err
	} else if area != nil {
		if es, _ := area.List(sys, vfs.VersionsUnder("/buckets/"+name)); len(es) > 0 {
			return adapter.ErrBucketNotEmpty
		}
	}
	if err := d.vol.Remove(sys, "buckets/"+name); errors.Is(err, vfs.ErrNotEmpty) {
		return adapter.ErrBucketNotEmpty
	} else if err != nil {
		return err
	}
	delete(d.made, name)
	return nil
}

func (d *buckets) Bucket(_ context.Context, user, name string) (adapter.Bucket, error) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	m, ok := d.made[name]
	if !ok {
		return adapter.Bucket{}, nil
	}
	return adapter.Bucket{Tags: m.tags, CORS: m.cors, Versioning: d.versioning[name], ObjectLock: d.locks[name], Lifecycle: d.lifecycles[name],
		Manage: m.maker == user}, nil
}

func (d *buckets) SetBucketLifecycle(_ context.Context, user, name string, rules []byte) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if _, err := d.mine(user, name); err != nil {
		return err
	}
	if d.lifecycles == nil {
		d.lifecycles = map[string][]byte{}
	}
	d.lifecycles[name] = rules
	if rules == nil {
		delete(d.lifecycles, name)
	}
	return nil
}

func (d *buckets) Lifecycles(context.Context) ([]adapter.Lifecycle, error) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	var out []adapter.Lifecycle
	for name, rules := range d.lifecycles {
		out = append(out, adapter.Lifecycle{Rules: rules, Grant: adapter.Grant{ID: d.made[name].id, Share: name, Volume: d.vol,
			Root: "/buckets/" + name, Writable: true, Versioning: d.versioning[name], ObjectLock: d.locks[name], Actor: vfs.System}})
	}
	return out, nil
}

func (d *buckets) LifecycleRan(_ context.Context, name string, did adapter.LifecycleReport) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if d.ran == nil {
		d.ran = map[string]adapter.LifecycleReport{}
	}
	d.ran[name] = did
}

func (d *buckets) SetBucketPolicy(_ context.Context, user, name string, doc []byte, public bool) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if _, err := d.mine(user, name); err != nil && !(name == "docs" && user == "alice") {
		return err
	}
	if public && !d.publicOn {
		return adapter.ErrPublicOff
	}
	if d.policies == nil {
		d.policies = map[string]policy{}
	}
	d.policies[name] = policy{by: user, public: public, doc: doc}
	if doc == nil {
		delete(d.policies, name)
	}
	return nil
}

func (d *buckets) BucketPolicy(_ context.Context, name string) ([]byte, error) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	return d.policies[name].doc, nil
}

func (d *buckets) PublicReader(_ context.Context, name string) (string, error) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	p := d.policies[name]
	if !p.public || !d.publicOn {
		return "", adapter.ErrDenied
	}
	return p.by, nil
}

func (d *buckets) UserExists(_ context.Context, name string) (bool, error) {
	_, ok := actors[name]
	return ok, nil
}

// setPublic turns public buckets on or off.
func (d *buckets) setPublic(on bool) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	d.publicOn = on
}

// lastRun is what a bucket's lifecycle rules last did.
func (d *buckets) lastRun(name string) adapter.LifecycleReport {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	return d.ran[name]
}

func (d *buckets) SetBucketTags(_ context.Context, user, name string, tags map[string]string) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	m, err := d.mine(user, name)
	if err == nil {
		m.tags = tags
	}
	return err
}

func (d *buckets) SetBucketCORS(_ context.Context, user, name string, cors []byte) error {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	m, err := d.mine(user, name)
	if err == nil {
		m.cors = cors
	}
	return err
}

func (d *buckets) BucketCORS(_ context.Context, name string) ([]byte, error) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	if m, ok := d.made[name]; ok {
		return m.cors, nil
	}
	return nil, nil
}

func listBuckets(t *testing.T, c *s3.Client) []string {
	t.Helper()
	l, err := c.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		t.Fatalf("list buckets: %v", err)
	}
	var out []string
	for _, x := range l.Buckets {
		out = append(out, *x.Name)
	}
	return out
}

// TestBuckets: a user allowed to makes a bucket over S3, alone in it, with
// S3's names; deletes it once empty, its unfinished uploads with it; and
// what isn't theirs stays.
func TestBuckets(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()
	mk := func(c *s3.Client, name string, opts ...func(*s3.CreateBucketInput)) error {
		in := &s3.CreateBucketInput{Bucket: aws.String(name)}
		for _, o := range opts {
			o(in)
		}
		_, err := c.CreateBucket(ctx, in)
		return err
	}

	want(t, "alice makes photos", mk(a, "photos"), "ok")
	if got := listBuckets(t, a); !slices.Equal(got, []string{"docs", "photos", "pub"}) {
		t.Errorf("alice's buckets = %v", got)
	}
	if got := listBuckets(t, b); !slices.Equal(got, []string{"docs"}) {
		t.Errorf("bob's buckets = %v", got)
	}
	if en, err := e.vol.Stat(vfs.WithActor(ctx, vfs.System), "buckets/photos"); err != nil || en.Owner != aliceID {
		t.Errorf("the bucket's folder = %+v, %v; want alice's", en, err)
	}
	e.dir.bmu.Lock()
	if len(e.dir.peers) == 0 || e.dir.peers[0].Protocol != Protocol || !e.dir.peers[0].Addr.IsLoopback() {
		t.Errorf("the directory was told the peer %+v", e.dir.peers)
	}
	e.dir.bmu.Unlock()
	_, err := put(t, a, "photos", "cat.jpg", "meow")
	want(t, "alice puts into her bucket", err, "ok")
	_, err = b.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("photos")})
	if code(err) == "ok" {
		t.Error("bob reached alice's bucket")
	}

	want(t, "again", mk(a, "photos"), "BucketAlreadyOwnedByYou")
	want(t, "a share's name", mk(a, "docs"), "BucketAlreadyOwnedByYou")
	e.dir.bmu.Lock()
	e.dir.makers["bob"] = true
	e.dir.bmu.Unlock()
	want(t, "bob takes alice's name", mk(b, "photos"), "BucketAlreadyExists")
	sys := vfs.WithActor(ctx, vfs.System)
	e.vol.MkdirAll(sys, "buckets/taken", 0o755)
	want(t, "a folder that is there", mk(b, "taken"), "BucketAlreadyExists")
	for _, n := range []string{"Photos", "ab", "a_b", "-ab", "ab-", "a..b", "192.168.1.1", "xn--ab", "ab-s3alias", strings.Repeat("a", 64)} {
		want(t, "the name "+n, mk(a, n), "InvalidBucketName")
	}
	if err := mk(a, "open", func(in *s3.CreateBucketInput) {
		in.ACL = types.BucketCannedACLPublicRead
		in.ObjectOwnership = types.ObjectOwnershipBucketOwnerPreferred
	}); code(err) == "ok" {
		t.Error("made a public bucket")
	}
	want(t, "in another region", mk(a, "faraway", func(in *s3.CreateBucketInput) {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraintEuWest1}
	}), "InvalidLocationConstraint")
	want(t, "with tags", mk(a, "tagged", func(in *s3.CreateBucketInput) {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{Tags: []types.Tag{{Key: aws.String("team"), Value: aws.String("blue")}}}
	}), "ok")
	if tg, err := a.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String("tagged")}); err != nil || len(tg.TagSet) != 1 || *tg.TagSet[0].Key != "team" {
		t.Errorf("the new bucket's tags = %+v, %v", tg, err)
	}

	// Deleting: only empty, only the maker's.
	del := func(c *s3.Client, name string) error {
		_, err := c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(name)})
		return err
	}
	want(t, "delete with an object in it", del(a, "photos"), "BucketNotEmpty")
	want(t, "delete a share", del(a, "docs"), "AccessDenied")
	want(t, "bob deletes a share he reads", del(b, "docs"), "AccessDenied")
	a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("cat.jpg")})
	cm, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("photos"), Key: aws.String("big.bin")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("photos"), Key: aws.String("big.bin"), UploadId: cm.UploadId,
		PartNumber: aws.Int32(1), Body: strings.NewReader("part")})
	want(t, "a part", err, "ok")
	keep, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("other.bin")})
	if err != nil {
		t.Fatal(err)
	}
	want(t, "delete the empty bucket", del(a, "photos"), "ok")
	if got := listBuckets(t, a); slices.Contains(got, "photos") {
		t.Errorf("alice's buckets = %v", got)
	}
	if _, err := e.vol.Stat(sys, "buckets/photos"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the folder stayed: %v", err)
	}
	area, _ := e.vol.Uploads(sys)
	if _, err := area.Stat(sys, uploadDir(*cm.UploadId)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the bucket's upload stayed: %v", err)
	}
	if _, err := area.Stat(sys, uploadDir(*keep.UploadId)); err != nil {
		t.Errorf("another bucket's upload went: %v", err)
	}
}

// TestBucketTagsAndCORS: a bucket's maker changes its tags and CORS rules;
// nobody else may; a browser's preflight is answered from the rules.
func TestBucketTagsAndCORS(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	if _, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	_, err := a.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String("site")})
	want(t, "no tags yet", err, "NoSuchTagSet")
	_, err = a.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String("site"),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("env"), Value: aws.String("test")}, {Key: aws.String("team"), Value: aws.String("web")}}}})
	want(t, "put tags", err, "ok")
	tg, err := a.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String("site")})
	if err != nil || len(tg.TagSet) != 2 {
		t.Errorf("tags = %+v, %v", tg, err)
	}
	_, err = a.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String("docs"),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("k"), Value: aws.String("v")}}}})
	want(t, "tags on a share alice didn't make", err, "AccessDenied")
	_, err = a.DeleteBucketTagging(ctx, &s3.DeleteBucketTaggingInput{Bucket: aws.String("site")})
	want(t, "delete tags", err, "ok")
	_, err = a.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String("site")})
	want(t, "tags gone", err, "NoSuchTagSet")

	_, err = a.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String("site")})
	want(t, "no CORS yet", err, "NoSuchCORSConfiguration")
	preflight := func(bucket string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest(http.MethodOptions, e.url+"/"+bucket+"/page.html", nil)
		r.Header.Set("Origin", "https://app.example")
		r.Header.Set("Access-Control-Request-Method", "GET")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	if res := preflight("site"); res.StatusCode != http.StatusForbidden {
		t.Errorf("a preflight with no rules = %s", res.Status)
	}
	_, err = a.PutBucketCors(ctx, &s3.PutBucketCorsInput{Bucket: aws.String("site"), CORSConfiguration: &types.CORSConfiguration{
		CORSRules: []types.CORSRule{{AllowedOrigins: []string{"https://app.example"}, AllowedMethods: []string{"GET"}, MaxAgeSeconds: aws.Int32(60)}}}})
	want(t, "put CORS", err, "ok")
	c, err := a.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String("site")})
	if err != nil || len(c.CORSRules) != 1 || c.CORSRules[0].AllowedOrigins[0] != "https://app.example" {
		t.Errorf("CORS = %+v, %v", c, err)
	}
	res := preflight("site")
	if res.StatusCode != http.StatusOK || res.Header.Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Errorf("a preflight = %s, %v", res.Status, res.Header)
	}
	if res := preflight("nothing-here"); res.StatusCode != http.StatusForbidden {
		t.Errorf("a preflight for no bucket = %s", res.Status)
	}
	// The page's own request, signed, gets the headers too.
	put(t, a, "site", "page.html", "<p>hi</p>")
	signed, err := s3.NewPresignClient(a).PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("site"), Key: aws.String("page.html")})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := http.NewRequest(http.MethodGet, signed.URL, nil)
	r.Header.Set("Origin", "https://app.example")
	res, err = http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Errorf("the page's GET = %s, %v", res.Status, res.Header)
	}
	_, err = a.PutBucketCors(ctx, &s3.PutBucketCorsInput{Bucket: aws.String("docs"), CORSConfiguration: &types.CORSConfiguration{
		CORSRules: []types.CORSRule{{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}}}}})
	want(t, "CORS on a share alice didn't make", err, "AccessDenied")
	_, err = a.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: aws.String("site")})
	want(t, "delete CORS", err, "ok")
	if res := preflight("site"); res.StatusCode != http.StatusForbidden {
		t.Errorf("a preflight after the rules went = %s", res.Status)
	}
}

// TestObjectTags: tags set with an object, read and replaced on their
// own, kept by copies unless replaced, counted by GET, and kept when the
// file changes over another protocol.
func TestObjectTags(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()
	tagsOf := func(c *s3.Client, key string) (map[string]string, error) {
		out, err := c.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String(key)})
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		for _, tg := range out.TagSet {
			m[*tg.Key] = *tg.Value
		}
		return m, nil
	}
	_, err := put(t, a, "docs", "report.pdf", "pdf", func(in *s3.PutObjectInput) { in.Tagging = aws.String("year=2026&kind=report") })
	want(t, "put with tags", err, "ok")
	if m, err := tagsOf(a, "report.pdf"); err != nil || m["year"] != "2026" || m["kind"] != "report" || len(m) != 2 {
		t.Errorf("the tags: %v, %v", m, err)
	}
	// As S3's ACLs have it, reading the object is not reading its tags.
	_, err = tagsOf(b, "report.pdf")
	want(t, "bob reads the tags", err, "AccessDenied")
	if _, g, err := get(t, a, "docs", "report.pdf"); err != nil || g.TagCount == nil || *g.TagCount != 2 {
		t.Errorf("GET's tag count = %+v, %v", g, err)
	}
	_, err = put(t, a, "docs", "bad.txt", "x", func(in *s3.PutObjectInput) { in.Tagging = aws.String(strings.Repeat("k", 129) + "=v") })
	if code(err) == "ok" {
		t.Error("a tag key of 129 characters")
	}

	set := func(c *s3.Client, key string, tags ...string) error {
		var ts []types.Tag
		for i := 0; i+1 < len(tags); i += 2 {
			ts = append(ts, types.Tag{Key: aws.String(tags[i]), Value: aws.String(tags[i+1])})
		}
		_, err := c.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String(key), Tagging: &types.Tagging{TagSet: ts}})
		return err
	}
	want(t, "bob tags a read-only share", set(b, "report.pdf", "x", "y"), "AccessDenied")
	want(t, "tags on nothing", set(a, "missing.txt", "x", "y"), "NoSuchKey")
	want(t, "replace the tags", set(a, "report.pdf", "status", "final"), "ok")
	if m, _ := tagsOf(a, "report.pdf"); len(m) != 1 || m["status"] != "final" {
		t.Errorf("replaced tags = %v", m)
	}
	_, err = a.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("report.pdf"), VersionId: aws.String("v1")})
	want(t, "a version", err, "NoSuchVersion")

	// Another protocol changing the bytes keeps the tags; an S3 write
	// replaces them.
	uctx := vfs.WithActor(ctx, vfs.Actor{User: aliceID})
	if err := e.vol.WriteFile(uctx, "docs/report.pdf", []byte("new pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m, _ := tagsOf(a, "report.pdf"); m["status"] != "final" {
		t.Errorf("tags after a change over another protocol = %v", m)
	}

	// Copies keep the source's tags unless they replace them.
	_, err = a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("copy.pdf"), CopySource: aws.String("docs/report.pdf")})
	want(t, "copy", err, "ok")
	if m, _ := tagsOf(a, "copy.pdf"); m["status"] != "final" {
		t.Errorf("the copy's tags = %v", m)
	}
	_, err = a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("copy2.pdf"), CopySource: aws.String("docs/report.pdf"),
		TaggingDirective: types.TaggingDirectiveReplace, Tagging: aws.String("copied=yes")})
	want(t, "copy, replacing the tags", err, "ok")
	if m, _ := tagsOf(a, "copy2.pdf"); len(m) != 1 || m["copied"] != "yes" {
		t.Errorf("the replaced copy's tags = %v", m)
	}

	_, err = put(t, a, "docs", "report.pdf", "plain")
	want(t, "an S3 write", err, "ok")
	if m, err := tagsOf(a, "report.pdf"); err != nil || len(m) != 0 {
		t.Errorf("tags after an S3 write = %v, %v", m, err)
	}

	// Multipart uploads take their tags at the start.
	cm, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("big.bin"), Tagging: aws.String("parts=1")})
	if err != nil {
		t.Fatal(err)
	}
	p, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("big.bin"), UploadId: cm.UploadId,
		PartNumber: aws.Int32(1), Body: strings.NewReader("only part")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("big.bin"), UploadId: cm.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{ETag: p.ETag, PartNumber: aws.Int32(1)}}}})
	want(t, "complete", err, "ok")
	if m, _ := tagsOf(a, "big.bin"); m["parts"] != "1" {
		t.Errorf("the multipart object's tags = %v", m)
	}

	_, err = a.DeleteObjectTagging(ctx, &s3.DeleteObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("big.bin")})
	want(t, "delete tags", err, "ok")
	if m, err := tagsOf(a, "big.bin"); err != nil || len(m) != 0 {
		t.Errorf("tags after delete = %v, %v", m, err)
	}
	_, err = a.DeleteObjectTagging(ctx, &s3.DeleteObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("big.bin")})
	want(t, "delete no tags", err, "ok")
}
