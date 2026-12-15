package s3

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// ---- Bucket policies (ADR-0076) ---------------------------------------------------

// The gateway checks a bucket's policy on every request, as S3 does: a
// statement that denies wins, one that allows lets a request through the
// gateway. TritonDrive still serves only what the caller's share gives
// them, so a policy can take away, never give.

// accountID names TritonDrive in policies: every user is
// "arn:aws:iam::tritondrive:user/<name>", and "tritondrive" or
// "arn:aws:iam::tritondrive:root" is all of them.
const accountID = "tritondrive"

const userARN = "arn:aws:iam::" + accountID + ":user/"

var (
	errPublicOff = s3err.APIError{Code: "AccessDenied", HTTPStatusCode: http.StatusForbidden,
		Description: "Public buckets are off on this TritonDrive: a policy can't let anyone read a bucket without a key. An administrator turns them on in Settings."}
	errPublicWrites = s3err.APIError{Code: "MalformedPolicy", HTTPStatusCode: http.StatusBadRequest,
		Description: "Only reading can be public: a statement that allows everyone (Principal \"*\") may allow only s3:Get and s3:List actions."}
	errPolicySize = s3err.APIError{Code: "MalformedPolicy", HTTPStatusCode: http.StatusBadRequest,
		Description: "Policies are at most 20 KB."}
)

// public says whether a request is an unsigned one the gateway let through
// for a public bucket.
func public(ctx context.Context) bool {
	pub, _ := ctx.Value(string(utils.ContextKeyPublicBucket)).(bool)
	acct, _ := ctx.Value(string(utils.ContextKeyAccount)).(auth.Account)
	return pub && acct.Access == ""
}

// publicShare is a public bucket's grant for an unsigned request: the
// share as the user who set its policy has it, read-only.
func (b *Backend) publicShare(ctx context.Context, bucket string) (adapter.Grant, error) {
	user, err := b.dir.PublicReader(ctx, bucket)
	if errors.Is(err, adapter.ErrDenied) {
		return adapter.Grant{}, denied()
	} else if err != nil {
		return adapter.Grant{}, err
	}
	grants, err := b.dir.Grants(ctx, user)
	if err != nil {
		return adapter.Grant{}, err
	}
	g, ok := adapter.Find(adapter.Through(grants, Protocol), bucket)
	if !ok {
		return adapter.Grant{}, denied()
	}
	g.Writable = false
	return g, nil
}

// publicPolicy says whether a policy lets anyone read the bucket without a
// key, and refuses one that lets anyone do more.
func publicPolicy(doc []byte) (bool, error) {
	p, err := auth.ParsePolicyDocument(doc)
	if err != nil {
		return false, err
	}
	public := false
	for _, st := range p.Statement {
		if _, all := st.Principals["*"]; !all || st.Effect != auth.BucketPolicyAccessTypeAllow {
			continue
		}
		for a := range st.Actions {
			if !strings.HasPrefix(string(a), "s3:Get") && !strings.HasPrefix(string(a), "s3:List") {
				return false, errPublicWrites
			}
		}
		public = true
	}
	return public, nil
}

// GetBucketPolicy implements backend.Backend, for the gateway's checks and
// for clients. It answers for any bucket name: the gateway asks before a
// caller is known, and "none" says nothing of whether a bucket exists.
func (b *Backend) GetBucketPolicy(ctx context.Context, bucket string) ([]byte, error) {
	doc, err := b.dir.BucketPolicy(ctx, bucket)
	if err != nil {
		return nil, err
	}
	if len(doc) == 0 {
		return nil, s3err.GetAPIError(s3err.ErrNoSuchBucketPolicy)
	}
	return doc, nil
}

// PutBucketPolicy implements backend.Backend. The gateway has checked
// the document and its users; the bucket's maker or an administrator
// sets it.
func (b *Backend) PutBucketPolicy(ctx context.Context, bucket string, policy []byte) (err error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return err
	}
	defer func() { b.report(g.Share, "bucket", err) }()
	if len(policy) > 20<<10 {
		return errPolicySize
	}
	// The gateway's buffer is reused for the next request.
	doc := bytes.Clone(policy)
	pub, err := publicPolicy(doc)
	if err != nil {
		return err
	}
	_, user, err := b.caller(ctx)
	if err != nil {
		return err
	}
	return policyErr(b.dir.SetBucketPolicy(ctx, user, bucket, doc, pub))
}

// DeleteBucketPolicy implements backend.Backend.
func (b *Backend) DeleteBucketPolicy(ctx context.Context, bucket string) (err error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return err
	}
	defer func() { b.report(g.Share, "bucket", err) }()
	_, user, err := b.caller(ctx)
	if err != nil {
		return err
	}
	return policyErr(b.dir.SetBucketPolicy(ctx, user, bucket, nil, false))
}

func policyErr(err error) error {
	switch {
	case errors.Is(err, adapter.ErrDenied):
		return denied()
	case errors.Is(err, adapter.ErrPublicOff):
		return errPublicOff
	}
	return err
}

// ResolvePrincipals implements auth.PrincipalResolver: the principals of a
// policy that name nobody. TritonDrive's are its users, by ARN, and its
// account, for all of them.
func (k keys) ResolvePrincipals(principals []string) ([]string, error) {
	var invalid []string
	for _, p := range principals {
		if p == accountID || p == "arn:aws:iam::"+accountID+":root" {
			continue
		}
		name, ok := strings.CutPrefix(p, userARN)
		if ok && name != "" {
			found, err := k.dir.UserExists(context.Background(), name)
			if err != nil {
				return nil, err
			}
			if found {
				continue
			}
		}
		invalid = append(invalid, p)
	}
	return invalid, nil
}

var _ auth.PrincipalResolver = keys{}
