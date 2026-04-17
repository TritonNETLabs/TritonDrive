// Package sftp serves SFTP over SSH via pkg/sftp.
//
// Preferred over FTP: one port, no separate data channel, no passive port
// range to punch through a firewall, and encrypted by construction rather than
// by bolting on TLS.
package sftp
