// SPDX-FileCopyrightText: Copyright 2026 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

package vcslocator

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A clone or fetch brings no more than it may: past the limit it fails
// with ErrTooLarge, whichever way the repository is read.
func TestMaxSize(t *testing.T) {
	t.Parallel()
	noAuth := WithSystemCredentials(false)
	big := strings.Repeat("0123456789abcdef", 4096) // 64 KiB
	repoDir, commitHash := initTestRepoWithFiles(t, map[string]string{"big.txt": big})
	addNote(t, repoDir, commitHash, big)
	allowFetchingCommits(t, repoDir)

	for _, tc := range []struct {
		name    string
		locator string
	}{
		{"a clone of the default branch", fileLocator(repoDir, "", "big.txt")},
		{"a commit fetched on its own", fileLocator(repoDir, commitHash, "big.txt")},
		{"a reference fetched on its own", fileLocator(repoDir, "refs/notes/commits", commitHash)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			err := CopyFile(tc.locator, &out, noAuth, WithMaxSize(1024))
			require.ErrorIs(t, err, ErrTooLarge)
			require.Zero(t, out.Len())

			// Enough room, and no limit at all: the file is read.
			for _, size := range []int64{1 << 20, 0} {
				out.Reset()
				require.NoError(t, CopyFile(tc.locator, &out, noAuth, WithMaxSize(size)))
				require.Equal(t, big, out.String())
			}

			// The default leaves a repository this size alone.
			out.Reset()
			require.NoError(t, CopyFile(tc.locator, &out, noAuth))
			require.Equal(t, big, out.String())
		})
	}

	t.Run("a group reports it for each locator", func(t *testing.T) {
		t.Parallel()
		var a, b bytes.Buffer
		err := CopyFileGroup(
			[]string{
				fileLocator(repoDir, "refs/notes/commits", commitHash),
				fileLocator(repoDir, "refs/notes/commits", "missing"),
			},
			[]io.Writer{&a, &b}, noAuth, WithMaxSize(1024),
		)
		require.ErrorIs(t, err, ErrTooLarge)
	})

	t.Run("a negative size is refused", func(t *testing.T) {
		t.Parallel()
		require.Error(t, CopyFile(fileLocator(repoDir, "", "big.txt"), io.Discard, WithMaxSize(-1)))
	})

	require.Equal(t, DefaultMaxSize, defaultOptions.MaxSize)
}

// With the system credentials turned off nothing of the machine's is used:
// ssh, which has no other credentials, is refused, and http keeps the ones
// it was given.
func TestSystemCredentialsOff(t *testing.T) {
	t.Parallel()
	off := options{ReadCredentials: false}

	auth, err := authForTransport(TransportSSH, &off)
	require.ErrorIs(t, err, ErrSystemCredentialsOff)
	require.Nil(t, auth)

	auth, err = authForTransport(TransportHTTPS, &off)
	require.NoError(t, err)
	require.Nil(t, auth)

	off.HttpUsername, off.HttpPassword = "user", "secret"
	auth, err = authForTransport(TransportHTTPS, &off)
	require.NoError(t, err)
	require.NotNil(t, auth)

	auth, err = authForTransport(TransportFile, &off)
	require.NoError(t, err)
	require.Nil(t, auth)

	// A clone over ssh fails before anything is dialed.
	err = CopyFile("git+ssh://git@example.invalid/owner/repo@main#README.md", io.Discard, WithSystemCredentials(false))
	require.ErrorIs(t, err, ErrSystemCredentialsOff)
}
