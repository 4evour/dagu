// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

package ssh

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A destination whose remote file is read-only can be downloaded again: the
// download replaces the local file instead of opening it for writing.
func TestDownloadFileReplacesReadOnlyDestination(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}

	handlers := &downloadTestHandlers{base: sftp.InMemHandler(), mode: 0o444}
	client := newDownloadTestClient(t, handlers)
	writeRemoteFile(t, client, "/out.txt", "first")

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "out.txt")
	t.Cleanup(func() { _ = os.Chmod(localPath, 0o600) })
	e := &sftpExecutor{stdout: io.Discard, stderr: io.Discard}

	require.NoError(t, e.downloadFile(t.Context(), client, "/out.txt", localPath))
	assertDownloadedFile(t, localPath, "first", 0o444)

	writeRemoteFile(t, client, "/out.txt", "second")
	require.NoError(t, e.downloadFile(t.Context(), client, "/out.txt", localPath))
	assertDownloadedFile(t, localPath, "second", 0o444)

	assertOnlyEntry(t, localDir, "out.txt")
}

// A failed copy leaves the previous local file untouched and removes the
// temporary file.
func TestDownloadFileCopyFailureKeepsExistingFile(t *testing.T) {
	t.Parallel()

	handlers := &downloadTestHandlers{
		base:    sftp.InMemHandler(),
		readErr: errors.New("remote read failure"),
	}
	client := newDownloadTestClient(t, handlers)
	writeRemoteFile(t, client, "/out.txt", "new content")

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "out.txt")
	require.NoError(t, os.WriteFile(localPath, []byte("old content"), 0o600))
	before, err := os.Stat(localPath)
	require.NoError(t, err)

	e := &sftpExecutor{stdout: io.Discard, stderr: io.Discard}
	err = e.downloadFile(t.Context(), client, "/out.txt", localPath)
	require.Error(t, err)
	assert.ErrorContains(t, err, "failed to copy file")

	data, err := os.ReadFile(localPath)
	require.NoError(t, err)
	assert.Equal(t, "old content", string(data))
	after, err := os.Stat(localPath)
	require.NoError(t, err)
	assert.Equal(t, before.Mode(), after.Mode())
	assertOnlyEntry(t, localDir, "out.txt")
}

// A failed replacement leaves the destination in place and removes the
// temporary file.
func TestDownloadFileReplaceFailureKeepsDestination(t *testing.T) {
	t.Parallel()

	handlers := &downloadTestHandlers{base: sftp.InMemHandler()}
	client := newDownloadTestClient(t, handlers)
	writeRemoteFile(t, client, "/out.txt", "new content")

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "out.txt")
	require.NoError(t, os.Mkdir(localPath, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localPath, "keep.txt"), []byte("keep"), 0o600))

	e := &sftpExecutor{stdout: io.Discard, stderr: io.Discard}
	err := e.downloadFile(t.Context(), client, "/out.txt", localPath)
	require.Error(t, err)
	assert.ErrorContains(t, err, "failed to replace local file")

	assertOnlyEntry(t, localDir, "out.txt")
	require.FileExists(t, filepath.Join(localPath, "keep.txt"))
}

func assertDownloadedFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, content, string(data))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, mode, info.Mode().Perm())
}

func assertOnlyEntry(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal(t, []string{name}, names)
}

func writeRemoteFile(t *testing.T, client *sftp.Client, name, content string) {
	t.Helper()
	file, err := client.Create(name)
	require.NoError(t, err)
	_, err = file.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

func newDownloadTestClient(t *testing.T, handlers *downloadTestHandlers) *sftp.Client {
	t.Helper()
	serverHandlers := sftp.Handlers{
		FileGet:  handlers,
		FilePut:  handlers,
		FileCmd:  handlers,
		FileList: handlers,
	}
	toServer, fromClient := io.Pipe()
	fromServer, toClient := io.Pipe()
	server := sftp.NewRequestServer(
		struct {
			io.Reader
			io.WriteCloser
		}{toServer, toClient},
		serverHandlers,
	)
	go func() { _ = server.Serve() }()
	client, err := sftp.NewClientPipe(fromServer, fromClient)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = toClient.Close()
		_ = client.Close()
		_ = server.Close()
	})
	return client
}

// downloadTestHandlers serves pkg/sftp's in-memory filesystem with a fixed
// file mode and an optional read error.
type downloadTestHandlers struct {
	base    sftp.Handlers
	mode    os.FileMode
	readErr error
}

func (h *downloadTestHandlers) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	reader, err := h.base.FileGet.Fileread(r)
	if err != nil || h.readErr == nil {
		return reader, err
	}
	return &errorReaderAt{err: h.readErr}, nil
}

func (h *downloadTestHandlers) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	return h.base.FilePut.Filewrite(r)
}

func (h *downloadTestHandlers) Filecmd(r *sftp.Request) error {
	return h.base.FileCmd.Filecmd(r)
}

func (h *downloadTestHandlers) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	lister, err := h.base.FileList.Filelist(r)
	if err != nil || h.mode == 0 {
		return lister, err
	}
	return &modeLister{ListerAt: lister, mode: h.mode}, nil
}

type errorReaderAt struct {
	err error
}

func (r *errorReaderAt) ReadAt([]byte, int64) (int, error) {
	return 0, r.err
}

type modeLister struct {
	sftp.ListerAt
	mode os.FileMode
}

func (l *modeLister) ListAt(entries []os.FileInfo, offset int64) (int, error) {
	n, err := l.ListerAt.ListAt(entries, offset)
	for i := range n {
		entries[i] = modeFileInfo{FileInfo: entries[i], mode: l.mode}
	}
	return n, err
}

type modeFileInfo struct {
	os.FileInfo
	mode os.FileMode
}

func (f modeFileInfo) Mode() os.FileMode {
	return f.mode
}
