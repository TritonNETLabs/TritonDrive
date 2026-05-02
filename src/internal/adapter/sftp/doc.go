// Package sftp serves file shares over SFTP (SSH) via pkg/sftp and
// x/crypto/ssh.
//
// Preferred over FTP: one port, no separate data channel, no passive port
// range to punch through a firewall, and encrypted by construction. Users
// sign in with their share password; the root directory lists the shares
// they may access, each a folder; read-only shares refuse every change.
package sftp
