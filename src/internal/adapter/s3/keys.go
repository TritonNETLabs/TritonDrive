package s3

import (
	"context"
	"errors"

	"github.com/versity/versitygw/auth"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// keys is the gateway's account lookup: TritonDrive's S3 access keys, each
// acting as its user. Accounts are managed in TritonDrive, not through the
// gateway, and the gateway does not cache them, so a deleted key fails its
// next request.
type keys struct {
	dir adapter.S3Directory
}

var errManaged = errors.New("s3: access keys are managed in TritonDrive")

// GetUserAccount implements auth.IAMService.
func (k keys) GetUserAccount(access string) (auth.Account, error) {
	user, secret, err := k.dir.S3Key(context.Background(), access)
	if errors.Is(err, adapter.ErrDenied) {
		return auth.Account{}, auth.ErrNoSuchUser
	}
	if err != nil {
		return auth.Account{}, err
	}
	// "userplus" lets versitygw pass CreateBucket on to the backend,
	// whose Directory decides who may make buckets (ADR-0072); it changes
	// nothing else. The ARN names the user in bucket policies (ADR-0076).
	return auth.Account{Access: access, Secret: secret, Role: auth.RoleUserPlus, Arn: userARN + user}, nil
}

// ResolveAccounts implements auth.IAMService.
func (keys) ResolveAccounts(ids []string) ([]string, error) { return ids, nil }

// CreateAccount implements auth.IAMService.
func (keys) CreateAccount(auth.Account) error { return errManaged }

// UpdateUserAccount implements auth.IAMService.
func (keys) UpdateUserAccount(string, auth.MutableProps) error { return errManaged }

// DeleteUserAccount implements auth.IAMService.
func (keys) DeleteUserAccount(string) error { return errManaged }

// ListUserAccounts implements auth.IAMService.
func (keys) ListUserAccounts() ([]auth.Account, error) { return nil, nil }

// Shutdown implements auth.IAMService.
func (keys) Shutdown() error { return nil }

var _ auth.IAMService = keys{}
