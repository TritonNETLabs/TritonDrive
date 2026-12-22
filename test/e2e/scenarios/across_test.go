package scenarios

import (
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The files suite: files used over several protocols at once. Small files
// and every byte checked: it is about reading right, not about speed, and
// runs on every push.

// across: a file written with one client, then written again, read whole
// over each of the others: the web app, WebDAV, SFTP, SMB and NFS mounts
// kept open, and S3. They use the crossed share, set up as one edited over
// several protocols at once: on a share whose SMB clients may cache, they
// show old content of files changed over other protocols (ADR-0028).
func across(t *testing.T, writer runner.Client, readers ...runner.Client) {
	crossed.Start(t, "across protocols", writer.Protocol, writer.Name).Across(writer, readers)
}

// crossed is the bench as the crossed share's clients see it.
var crossed *runner.Bench

func TestAcrossFromWebApp(t *testing.T) {
	c := crossed
	across(t, c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestAcrossFromWebDAVCurl(t *testing.T) {
	c := crossed
	across(t, c.WebDAVCurl(t), c.WebApp(), c.SFTP(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestAcrossFromSFTPOpenSSH(t *testing.T) {
	c := crossed
	across(t, c.SFTP(t), c.WebApp(), c.WebDAVCurl(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestAcrossFromSMBKernel(t *testing.T) {
	c := crossed
	across(t, c.SMBKernel(t), c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestAcrossFromNFS42Kernel(t *testing.T) {
	c := crossed
	across(t, c.NFSKernel(t, "4.2"), c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.SMBKernel(t), c.S3Curl(t))
}

func TestAcrossFromS3Curl(t *testing.T) {
	c := crossed
	across(t, c.S3Curl(t), c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"))
}

// reread: small files read again and again on a mount kept mounted, then
// half of them changed over the web app and all read once more, every byte
// checked. NFS 4.2 with read delegations (ADR-0043) -- without them on a
// run with E2E_NFS_DELEGATIONS=off -- NFSv3, which has none, and SMB, whose
// clients cache under leases on this share.
func reread(t *testing.T, c runner.Client) {
	bench.Start(t, "reread", c.Protocol, c.Name).Reread(c, bench.WebApp(), bench.Count(runner.RereadCount), runner.SmallFileSize)
}

func TestAcrossRereadNFS42Kernel(t *testing.T) { reread(t, bench.NFSKernel(t, "4.2")) }
func TestAcrossRereadNFS3Kernel(t *testing.T)  { reread(t, bench.NFSKernel(t, "3")) }
func TestAcrossRereadSMBKernel(t *testing.T)   { reread(t, bench.SMBKernel(t)) }
