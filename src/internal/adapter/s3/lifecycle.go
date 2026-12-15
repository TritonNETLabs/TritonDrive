package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"
)

// ---- Lifecycle rules (ADR-0075) ---------------------------------------------------

// lifecycleConfig is a bucket's lifecycle rules: as S3 clients send them,
// in XML, and as they are kept, in JSON.
type lifecycleConfig struct {
	XMLName xml.Name        `xml:"LifecycleConfiguration" json:"-"`
	Rules   []lifecycleRule `xml:"Rule" json:"rules"`
}

// lifecycleAnswer is lifecycleConfig as GetBucketLifecycleConfiguration
// answers it.
type lifecycleAnswer struct {
	XMLName xml.Name        `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LifecycleConfiguration"`
	Rules   []lifecycleRule `xml:"Rule"`
}

type lifecycleRule struct {
	ID     string `xml:"ID,omitempty" json:"id"`
	Status string `xml:"Status" json:"status"`
	// Prefix is the old way of filtering by prefix: a rule that has it
	// is kept with a Filter instead.
	Prefix                         *string            `xml:"Prefix" json:"-"`
	Filter                         *lifecycleFilter   `xml:"Filter" json:"filter,omitempty"`
	Expiration                     *lifecycleExpiry   `xml:"Expiration" json:"expiration,omitempty"`
	NoncurrentVersionExpiration    *noncurrentExpiry  `xml:"NoncurrentVersionExpiration" json:"noncurrent,omitempty"`
	AbortIncompleteMultipartUpload *uploadExpiry      `xml:"AbortIncompleteMultipartUpload" json:"uploads,omitempty"`
	Transitions                    []lifecycleRefused `xml:"Transition" json:"-"`
	NoncurrentVersionTransitions   []lifecycleRefused `xml:"NoncurrentVersionTransition" json:"-"`
}

// lifecycleRefused is an action TritonDrive doesn't offer: only whether a
// rule has it matters.
type lifecycleRefused struct {
	Inner string `xml:",innerxml"`
}

type lifecycleFilter struct {
	Prefix  *string       `xml:"Prefix" json:"prefix,omitempty"`
	Tag     *lifecycleTag `xml:"Tag" json:"tag,omitempty"`
	Larger  *int64        `xml:"ObjectSizeGreaterThan" json:"larger,omitempty"`
	Smaller *int64        `xml:"ObjectSizeLessThan" json:"smaller,omitempty"`
	And     *lifecycleAnd `xml:"And" json:"and,omitempty"`
}

type lifecycleAnd struct {
	Prefix  *string        `xml:"Prefix" json:"prefix,omitempty"`
	Tags    []lifecycleTag `xml:"Tag" json:"tags,omitempty"`
	Larger  *int64         `xml:"ObjectSizeGreaterThan" json:"larger,omitempty"`
	Smaller *int64         `xml:"ObjectSizeLessThan" json:"smaller,omitempty"`
}

type lifecycleTag struct {
	Key   string `xml:"Key" json:"key"`
	Value string `xml:"Value" json:"value"`
}

type lifecycleExpiry struct {
	Days *int32 `xml:"Days" json:"days,omitempty"`
	// Date is midnight UTC, in RFC 3339.
	Date   *string `xml:"Date" json:"date,omitempty"`
	Marker *bool   `xml:"ExpiredObjectDeleteMarker" json:"marker,omitempty"`
}

type noncurrentExpiry struct {
	Days  *int32 `xml:"NoncurrentDays" json:"days,omitempty"`
	Newer *int32 `xml:"NewerNoncurrentVersions" json:"newer,omitempty"`
}

type uploadExpiry struct {
	Days *int32 `xml:"DaysAfterInitiation" json:"days,omitempty"`
}

// The most rules a bucket has, and the largest configuration taken, as
// on S3.
const (
	lifecycleRulesMax = 1000
	lifecycleBodyMax  = 1 << 20
)

func lifecycleInvalid(format string) error {
	return s3err.APIError{Code: "InvalidArgument", HTTPStatusCode: http.StatusBadRequest, Description: format}
}

func lifecycleRefusal(format string) error {
	return s3err.APIError{Code: "InvalidRequest", HTTPStatusCode: http.StatusBadRequest, Description: format}
}

var (
	errNoLifecycle = s3err.APIError{Code: "NoSuchLifecycleConfiguration", HTTPStatusCode: http.StatusNotFound,
		Description: "The lifecycle configuration does not exist."}
	errNoTransitions = lifecycleRefusal("TritonDrive keeps every object in one storage class: lifecycle rules can expire objects and versions, not move them.")
)

// parseLifecycle reads and checks a bucket's lifecycle rules, as S3
// does. A rule without an ID gets one.
func parseLifecycle(body []byte) (lifecycleConfig, error) {
	var c lifecycleConfig
	if err := xml.Unmarshal(body, &c); err != nil || c.XMLName.Local != "LifecycleConfiguration" || len(c.Rules) == 0 || len(c.Rules) > lifecycleRulesMax {
		return c, s3err.GetAPIError(s3err.ErrMalformedXML)
	}
	ids := map[string]bool{}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.ID == "" {
			r.ID = random(16)
		}
		switch {
		case len(r.ID) > 255:
			return c, lifecycleInvalid("A rule's ID is at most 255 characters long.")
		case ids[r.ID]:
			return c, lifecycleInvalid("Each rule needs an ID of its own.")
		case r.Status != "Enabled" && r.Status != "Disabled":
			return c, s3err.GetAPIError(s3err.ErrMalformedXML)
		case r.Prefix != nil && r.Filter != nil, r.Prefix == nil && r.Filter == nil:
			return c, s3err.GetAPIError(s3err.ErrMalformedXML)
		}
		ids[r.ID] = true
		if r.Prefix != nil {
			r.Filter, r.Prefix = &lifecycleFilter{Prefix: r.Prefix}, nil
		}
		if err := r.Filter.check(); err != nil {
			return c, err
		}
		if len(r.Transitions) > 0 || len(r.NoncurrentVersionTransitions) > 0 {
			return c, errNoTransitions
		}
		if r.Expiration == nil && r.NoncurrentVersionExpiration == nil && r.AbortIncompleteMultipartUpload == nil {
			return c, lifecycleRefusal("A rule needs at least one action.")
		}
		tagged := r.Filter.Tag != nil || r.Filter.And != nil && len(r.Filter.And.Tags) > 0
		sized := r.Filter.sized()
		if e := r.Expiration; e != nil {
			n := 0
			for _, set := range []bool{e.Days != nil, e.Date != nil, e.Marker != nil} {
				if set {
					n++
				}
			}
			if n != 1 {
				return c, s3err.GetAPIError(s3err.ErrMalformedXML)
			}
			if e.Days != nil && *e.Days <= 0 {
				return c, lifecycleInvalid("'Days' for Expiration action must be a positive integer.")
			}
			if e.Date != nil {
				d, err := parseLifecycleDate(*e.Date)
				if err != nil {
					return c, err
				}
				e.Date = ptr(d.Format(time.RFC3339))
			}
			if e.Marker != nil && (tagged || sized) {
				return c, lifecycleRefusal("ExpiredObjectDeleteMarker can't be used with tag or size filters.")
			}
		}
		if n := r.NoncurrentVersionExpiration; n != nil {
			if n.Days == nil || *n.Days <= 0 {
				return c, lifecycleInvalid("'NoncurrentDays' for NoncurrentVersionExpiration action must be a positive integer.")
			}
			if n.Newer != nil && (*n.Newer < 1 || *n.Newer > 100) {
				return c, lifecycleInvalid("'NewerNoncurrentVersions' must be from 1 to 100.")
			}
		}
		if u := r.AbortIncompleteMultipartUpload; u != nil {
			if u.Days == nil || *u.Days <= 0 {
				return c, lifecycleInvalid("'DaysAfterInitiation' for AbortIncompleteMultipartUpload action must be a positive integer.")
			}
			if tagged || sized {
				return c, lifecycleRefusal("AbortIncompleteMultipartUpload can't be used with tag or size filters: uploads have neither yet.")
			}
		}
	}
	return c, nil
}

// parseLifecycleDate reads an Expiration's date: midnight UTC, as S3
// requires.
func parseLifecycleDate(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02"} {
		if d, err := time.Parse(layout, s); err == nil {
			if d = d.UTC(); !d.Equal(d.Truncate(24 * time.Hour)) {
				return time.Time{}, lifecycleInvalid("'Date' must be at midnight GMT.")
			}
			return d, nil
		}
	}
	return time.Time{}, lifecycleInvalid("'Date' must be a date in ISO 8601 form.")
}

// check checks a filter: one condition, or several under And.
func (f *lifecycleFilter) check() error {
	n := 0
	for _, set := range []bool{f.Prefix != nil, f.Tag != nil, f.Larger != nil, f.Smaller != nil, f.And != nil} {
		if set {
			n++
		}
	}
	if n > 1 {
		return s3err.GetAPIError(s3err.ErrMalformedXML)
	}
	larger, smaller, tags := f.Larger, f.Smaller, []lifecycleTag{}
	if f.Tag != nil {
		tags = append(tags, *f.Tag)
	}
	if a := f.And; a != nil {
		larger, smaller, tags = a.Larger, a.Smaller, a.Tags
	}
	seen := map[string]bool{}
	for _, t := range tags {
		if len(t.Key) == 0 || len(t.Key) > 128 || len(t.Value) > 256 || seen[t.Key] {
			return lifecycleInvalid("A filter's tags have keys of 1 to 128 characters, each once, and values of up to 256.")
		}
		seen[t.Key] = true
	}
	if larger != nil && *larger < 0 || smaller != nil && *smaller <= 0 || larger != nil && smaller != nil && *larger >= *smaller {
		return lifecycleInvalid("'ObjectSizeGreaterThan' must be less than 'ObjectSizeLessThan', and neither negative.")
	}
	return nil
}

func (f *lifecycleFilter) sized() bool {
	return f.Larger != nil || f.Smaller != nil || f.And != nil && (f.And.Larger != nil || f.And.Smaller != nil)
}

// matches says whether the filter takes an object of key, tags and size.
func (f *lifecycleFilter) matches(key string, tags map[string]string, size int64) bool {
	prefix, larger, smaller, want := f.Prefix, f.Larger, f.Smaller, []lifecycleTag{}
	if f.Tag != nil {
		want = append(want, *f.Tag)
	}
	if a := f.And; a != nil {
		prefix, larger, smaller, want = a.Prefix, a.Larger, a.Smaller, a.Tags
	}
	if prefix != nil && !strings.HasPrefix(key, *prefix) || larger != nil && size <= *larger || smaller != nil && size >= *smaller {
		return false
	}
	for _, t := range want {
		if v, ok := tags[t.Key]; !ok || v != t.Value {
			return false
		}
	}
	return true
}

// tagged says whether the filter looks at tags.
func (f *lifecycleFilter) tagged() bool {
	return f.Tag != nil || f.And != nil && len(f.And.Tags) > 0
}

// decodeLifecycle reads the rules as they are kept.
func decodeLifecycle(raw []byte) (lifecycleConfig, error) {
	var c lifecycleConfig
	err := json.Unmarshal(raw, &c)
	return c, err
}

// GetBucketLifecycleConfiguration, as versitygw would call it: anyone
// who can use the bucket reads its rules.
func (b *Backend) getLifecycle(ctx context.Context, bucket string) ([]byte, error) {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return nil, err
	}
	bk, err := b.dir.Bucket(ctx, user, bucket)
	if err != nil {
		return nil, bucketErr(err, bucket)
	}
	if len(bk.Lifecycle) == 0 {
		return nil, errNoLifecycle
	}
	c, err := decodeLifecycle(bk.Lifecycle)
	if err != nil {
		return nil, err
	}
	out, err := xml.Marshal(lifecycleAnswer{Rules: c.Rules})
	return append([]byte(xml.Header), out...), err
}

// putLifecycle replaces a bucket's rules: its maker's and administrators'.
func (b *Backend) putLifecycle(ctx context.Context, bucket string, body []byte, md5sum string) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	if md5sum != "" {
		want, err := base64.StdEncoding.DecodeString(md5sum)
		if err != nil || len(want) != md5.Size {
			return s3err.GetAPIError(s3err.ErrInvalidDigest)
		}
		if got := md5.Sum(body); !bytes.Equal(got[:], want) {
			return s3err.GetAPIError(s3err.ErrBadDigest)
		}
	}
	c, err := parseLifecycle(body)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return bucketErr(b.dir.SetBucketLifecycle(requester(ctx), user, bucket, raw), bucket)
}

// deleteLifecycle removes a bucket's rules.
func (b *Backend) deleteLifecycle(ctx context.Context, bucket string) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	return bucketErr(b.dir.SetBucketLifecycle(requester(ctx), user, bucket, nil), bucket)
}

// lifecycleCalls answers S3's lifecycle calls, which versitygw routes to
// a NotImplemented answer: it lets the gateway check the request, its
// signature and its bucket first, as for any bucket call, and answers in
// its place once it has.
func (b *Backend) lifecycleCalls(c fiber.Ctx) error {
	method := c.Method()
	if !c.Request().URI().QueryArgs().Has("lifecycle") ||
		method != fiber.MethodGet && method != fiber.MethodPut && method != fiber.MethodDelete {
		return c.Next()
	}
	if err := c.Next(); err != nil || c.Response().StatusCode() != http.StatusNotImplemented {
		return err // refused before the gateway's answer: signature, bucket, ...
	}
	bucket := strings.TrimSuffix(strings.TrimPrefix(c.Path(), "/"), "/")
	if bucket == "" || strings.Contains(bucket, "/") {
		return nil
	}
	ctx := c.RequestCtx()
	var (
		body   []byte
		status = http.StatusOK
		err    error
	)
	switch method {
	case fiber.MethodGet:
		body, err = b.getLifecycle(ctx, bucket)
	case fiber.MethodPut:
		if c.Request().Header.ContentLength() > lifecycleBodyMax {
			err = s3err.GetAPIError(s3err.ErrMalformedXML)
		} else if raw := c.BodyRaw(); len(raw) > lifecycleBodyMax {
			err = s3err.GetAPIError(s3err.ErrMalformedXML)
		} else {
			err = b.putLifecycle(ctx, bucket, bytes.Clone(raw), c.Get("Content-MD5"))
		}
	case fiber.MethodDelete:
		err, status = b.deleteLifecycle(ctx, bucket), http.StatusNoContent
	}
	requestID, hostID := utils.EnsureRequestIDs(c)
	c.Response().ResetBody()
	if err != nil {
		var serr s3err.S3Error
		if !errors.As(err, &serr) {
			serr = s3err.GetAPIError(s3err.ErrInternalError)
		}
		c.Response().Header.SetContentType(fiber.MIMEApplicationXML)
		return c.Status(serr.StatusCode()).Send(serr.XMLBody(requestID, hostID))
	}
	if body == nil {
		c.Response().Header.Del(fiber.HeaderContentType)
		c.Status(status)
		return nil
	}
	c.Response().Header.SetContentType(fiber.MIMEApplicationXML)
	return c.Status(status).Send(body)
}
