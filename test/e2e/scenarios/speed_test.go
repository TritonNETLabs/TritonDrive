package scenarios

import (
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The speed scenarios (PLAN.md, phase 3). Every client writes a large file
// and many small ones at LAN latency to the clouds, and reads them back
// cold -- TritonDrive restarted with an empty cache -- and warm. One client
// does it again under each other cloud profile; fio runs on the mounts;
// several clients run at once. The figures go to the report and to
// baseline.json; only a wrong byte or an error fails a scenario.

// largeFile: 1 GiB written, in the clouds, read cold, read warm.
func largeFile(t *testing.T, c runner.Client) {
	bench.Start(t, "large file", c.Protocol, c.Name).LargeFile(c, bench.Size(runner.LargeFileSize), "")
}

// smallFiles: 10,000 files of 20 KiB written, in the clouds, read cold,
// read warm.
func smallFiles(t *testing.T, c runner.Client) {
	bench.Start(t, "small files", c.Protocol, c.Name).SmallFiles(c, bench.Count(runner.SmallFileCount), runner.SmallFileSize, "")
}

func TestSpeedLargeFileWebApp(t *testing.T)       { largeFile(t, bench.WebApp()) }
func TestSpeedLargeFileWebDAVCurl(t *testing.T)   { largeFile(t, bench.WebDAVCurl(t)) }
func TestSpeedLargeFileWebDAVDavfs2(t *testing.T) { largeFile(t, bench.WebDAVDavfs2(t)) }
func TestSpeedLargeFileWebDAVRclone(t *testing.T) { largeFile(t, bench.WebDAVRclone(t)) }
func TestSpeedLargeFileSFTPOpenSSH(t *testing.T)  { largeFile(t, bench.SFTP(t)) }
func TestSpeedLargeFileSFTPRclone(t *testing.T)   { largeFile(t, bench.SFTPRclone(t)) }
func TestSpeedLargeFileSMBKernel(t *testing.T)    { largeFile(t, bench.SMBKernel(t)) }
func TestSpeedLargeFileSMBClient(t *testing.T)    { largeFile(t, bench.SMBClient(t)) }
func TestSpeedLargeFileNFS42Kernel(t *testing.T)  { largeFile(t, bench.NFSKernel(t, "4.2")) }
func TestSpeedLargeFileNFS41Kernel(t *testing.T)  { largeFile(t, bench.NFSKernel(t, "4.1")) }
func TestSpeedLargeFileNFS3Kernel(t *testing.T)   { largeFile(t, bench.NFSKernel(t, "3")) }
func TestSpeedLargeFileS3AWSCLI(t *testing.T)     { largeFile(t, bench.S3AWSCLI(t)) }
func TestSpeedLargeFileS3Rclone(t *testing.T)     { largeFile(t, bench.S3Rclone(t)) }

func TestSpeedSmallFilesWebApp(t *testing.T)       { smallFiles(t, bench.WebApp()) }
func TestSpeedSmallFilesWebDAVCurl(t *testing.T)   { smallFiles(t, bench.WebDAVCurl(t)) }
func TestSpeedSmallFilesWebDAVDavfs2(t *testing.T) { smallFiles(t, bench.WebDAVDavfs2(t)) }
func TestSpeedSmallFilesWebDAVRclone(t *testing.T) { smallFiles(t, bench.WebDAVRclone(t)) }
func TestSpeedSmallFilesSFTPOpenSSH(t *testing.T)  { smallFiles(t, bench.SFTP(t)) }
func TestSpeedSmallFilesSFTPRclone(t *testing.T)   { smallFiles(t, bench.SFTPRclone(t)) }
func TestSpeedSmallFilesSMBKernel(t *testing.T)    { smallFiles(t, bench.SMBKernel(t)) }
func TestSpeedSmallFilesSMBClient(t *testing.T)    { smallFiles(t, bench.SMBClient(t)) }
func TestSpeedSmallFilesNFS42Kernel(t *testing.T)  { smallFiles(t, bench.NFSKernel(t, "4.2")) }
func TestSpeedSmallFilesNFS41Kernel(t *testing.T)  { smallFiles(t, bench.NFSKernel(t, "4.1")) }
func TestSpeedSmallFilesNFS3Kernel(t *testing.T)   { smallFiles(t, bench.NFSKernel(t, "3")) }
func TestSpeedSmallFilesS3AWSCLI(t *testing.T)     { smallFiles(t, bench.S3AWSCLI(t)) }
func TestSpeedSmallFilesS3Rclone(t *testing.T)     { smallFiles(t, bench.S3Rclone(t)) }

// The cloud profiles, on the NFS 4.2 mount: the large file and 2,000 small
// files with every cloud account 50 ms away, 200 ms away, and 50 ms away
// with 20 Mbit/s up and 100 Mbit/s down each.

func TestSpeedRegionalNFS42Kernel(t *testing.T) {
	bench.Start(t, "cloud profiles", "nfs", "kernel-4.2").CloudProfile(bench.NFSKernel(t, "4.2"), "regional")
}

func TestSpeedFarNFS42Kernel(t *testing.T) {
	bench.Start(t, "cloud profiles", "nfs", "kernel-4.2").CloudProfile(bench.NFSKernel(t, "4.2"), "far")
}

func TestSpeedCappedNFS42Kernel(t *testing.T) {
	bench.Start(t, "cloud profiles", "nfs", "kernel-4.2").CloudProfile(bench.NFSKernel(t, "4.2"), "capped")
}

// fio on each mount: sequential 1 MiB writes and reads, random 4 KiB
// reads, and random reads and writes mixed 70/30, direct I/O.

func fio(t *testing.T, c runner.Client) { bench.Start(t, "fio", c.Protocol, c.Name).Fio(c) }

func TestSpeedFioSMBKernel(t *testing.T)   { fio(t, bench.SMBKernel(t)) }
func TestSpeedFioNFS42Kernel(t *testing.T) { fio(t, bench.NFSKernel(t, "4.2")) }
func TestSpeedFioNFS41Kernel(t *testing.T) { fio(t, bench.NFSKernel(t, "4.1")) }
func TestSpeedFioNFS3Kernel(t *testing.T)  { fio(t, bench.NFSKernel(t, "3")) }

// SMB without client caching, as new shares are (ADR-0036): the crossed
// share, beside the main share's SMB figures, which let clients cache.
func TestSpeedLargeFileSMBKernelUncached(t *testing.T) {
	c := crossed.SMBKernel(t)
	crossed.Start(t, "large file", c.Protocol, c.Name+" uncached").LargeFile(c, crossed.Size(runner.LargeFileSize), "")
}

func TestSpeedFioSMBKernelUncached(t *testing.T) {
	c := crossed.SMBKernel(t)
	crossed.Start(t, "fio", c.Protocol, c.Name+" uncached").Fio(c)
}

// reread: small files read again and again on a mount kept mounted, then
// half of them changed over the web app and all read once more, every byte
// checked. NFS 4.2 with read delegations (ADR-0043) -- without them on a
// run with E2E_NFS_DELEGATIONS=off -- NFSv3, which has none, and SMB, whose
// clients cache under leases on this share.
func reread(t *testing.T, c runner.Client) {
	bench.Start(t, "reread", c.Protocol, c.Name).Reread(c, bench.WebApp(), bench.Count(runner.RereadCount), runner.SmallFileSize)
}

func TestSpeedRereadNFS42Kernel(t *testing.T) { reread(t, bench.NFSKernel(t, "4.2")) }
func TestSpeedRereadNFS3Kernel(t *testing.T)  { reread(t, bench.NFSKernel(t, "3")) }
func TestSpeedRereadSMBKernel(t *testing.T)   { reread(t, bench.SMBKernel(t)) }

// TestSpeedManyClients: six clients at once, four files at a time each --
// NFS 4.2 and 3, SMB, davfs2, S3 through rclone, and the web app -- write
// 16 files of 16 MiB each, then read them back at once, cold.
func TestSpeedManyClients(t *testing.T) {
	clients := []runner.Client{bench.NFSKernel(t, "4.2"), bench.NFSKernel(t, "3"), bench.SMBKernel(t),
		bench.WebDAVDavfs2(t), bench.S3Rclone(t), bench.WebApp()}
	bench.Start(t, "many clients", "all", "six at once").ManyClients(clients, 4)
}
