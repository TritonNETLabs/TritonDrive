package scenarios

import (
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The browsing scenarios (PLAN.md, phase 3): folders of 100, 1,000 and
// 10,000 files listed by every client; a tree of 100,000 files walked on
// the mounts; the first bytes of 1,000 files read cold, as a thumbnail view
// does; and how long a file written over one protocol takes to read whole
// over each other one. The folders they list and walk are made once a run,
// through NFS, and shared.

func listings(t *testing.T, c runner.Client) {
	bench.Start(t, "folder listings", c.Protocol, c.Name).Listings(c)
}

func TestBrowseListingsWebApp(t *testing.T)       { listings(t, bench.WebApp()) }
func TestBrowseListingsWebAppUser(t *testing.T)   { listings(t, bench.WebAppUser(t)) }
func TestBrowseListingsWebDAVCurl(t *testing.T)   { listings(t, bench.WebDAVCurl(t)) }
func TestBrowseListingsWebDAVDavfs2(t *testing.T) { listings(t, bench.WebDAVDavfs2(t)) }
func TestBrowseListingsWebDAVRclone(t *testing.T) { listings(t, bench.WebDAVRclone(t)) }
func TestBrowseListingsSFTPOpenSSH(t *testing.T)  { listings(t, bench.SFTP(t)) }
func TestBrowseListingsSFTPRclone(t *testing.T)   { listings(t, bench.SFTPRclone(t)) }
func TestBrowseListingsSMBKernel(t *testing.T)    { listings(t, bench.SMBKernel(t)) }
func TestBrowseListingsSMBClient(t *testing.T)    { listings(t, bench.SMBClient(t)) }
func TestBrowseListingsNFS42Kernel(t *testing.T)  { listings(t, bench.NFSKernel(t, "4.2")) }
func TestBrowseListingsNFS41Kernel(t *testing.T)  { listings(t, bench.NFSKernel(t, "4.1")) }
func TestBrowseListingsNFS3Kernel(t *testing.T)   { listings(t, bench.NFSKernel(t, "3")) }
func TestBrowseListingsS3AWSCLI(t *testing.T)     { listings(t, bench.S3AWSCLI(t)) }
func TestBrowseListingsS3Rclone(t *testing.T)     { listings(t, bench.S3Rclone(t)) }

func treeWalk(t *testing.T, c runner.Client) {
	bench.Start(t, "tree walk", c.Protocol, c.Name).TreeWalk(c)
}

func TestBrowseTreeWalkNFS42Kernel(t *testing.T) { treeWalk(t, bench.NFSKernel(t, "4.2")) }
func TestBrowseTreeWalkNFS3Kernel(t *testing.T)  { treeWalk(t, bench.NFSKernel(t, "3")) }
func TestBrowseTreeWalkSMBKernel(t *testing.T)   { treeWalk(t, bench.SMBKernel(t)) }

func thumbnails(t *testing.T, c runner.Client) {
	bench.Start(t, "thumbnails", c.Protocol, c.Name).Thumbnails(c)
}

func TestBrowseThumbnailsNFS42Kernel(t *testing.T) { thumbnails(t, bench.NFSKernel(t, "4.2")) }
func TestBrowseThumbnailsSMBKernel(t *testing.T)   { thumbnails(t, bench.SMBKernel(t)) }
func TestBrowseThumbnailsWebDAVCurl(t *testing.T)  { thumbnails(t, bench.WebDAVCurl(t)) }
func TestBrowseThumbnailsS3Curl(t *testing.T)      { thumbnails(t, bench.S3Curl(t)) }
func TestBrowseThumbnailsWebApp(t *testing.T)      { thumbnails(t, bench.WebApp()) }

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

func TestBrowseAcrossFromWebApp(t *testing.T) {
	c := crossed
	across(t, c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestBrowseAcrossFromWebDAVCurl(t *testing.T) {
	c := crossed
	across(t, c.WebDAVCurl(t), c.WebApp(), c.SFTP(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestBrowseAcrossFromSFTPOpenSSH(t *testing.T) {
	c := crossed
	across(t, c.SFTP(t), c.WebApp(), c.WebDAVCurl(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestBrowseAcrossFromSMBKernel(t *testing.T) {
	c := crossed
	across(t, c.SMBKernel(t), c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.NFSKernel(t, "4.2"), c.S3Curl(t))
}

func TestBrowseAcrossFromNFS42Kernel(t *testing.T) {
	c := crossed
	across(t, c.NFSKernel(t, "4.2"), c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.SMBKernel(t), c.S3Curl(t))
}

func TestBrowseAcrossFromS3Curl(t *testing.T) {
	c := crossed
	across(t, c.S3Curl(t), c.WebApp(), c.WebDAVCurl(t), c.SFTP(t), c.SMBKernel(t), c.NFSKernel(t, "4.2"))
}
