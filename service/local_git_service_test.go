// Copyright 2026 Jim Schubert
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-github/v29/github"
	"github.com/stretchr/testify/require"

	"github.com/jimschubert/changelog/model"
)

func Test_gitService_Process_resolvesTagTypes(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	commitAndTag := func(message, version string) {
		hash, err := worktree.Commit(message, &git.CommitOptions{
			Author:            signature,
			AllowEmptyCommits: true,
		})
		require.NoError(t, err)

		_, err = repo.CreateTag("light-"+version, hash, nil)
		require.NoError(t, err)
		_, err = repo.CreateTag("annotated-"+version, hash, &git.CreateTagOptions{
			Tagger:  signature,
			Message: version,
		})
		require.NoError(t, err)
	}

	commitAndTag("first", "v1")
	commitAndTag("second", "v2")
	commitAndTag("third", "v3")

	tests := []struct {
		name string
		from string
		to   string
	}{
		{"lightweight tags", "light-v1", "light-v3"},
		{"annotated tags", "annotated-v1", "annotated-v3"},
		{"annotated from", "annotated-v1", "light-v3"},
		{"lightweight from, annotated to", "light-v1", "annotated-v3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ElementsMatch(t, []string{"second", "third"}, processTitles(t, tt.from, tt.to))
		})
	}
}

func Test_gitService_Process_usesReachableGraphDifference(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	base := commitEmpty(t, worktree, signature, "base")
	main := commitEmpty(t, worktree, signature, "main")

	_, err := repo.CreateTag("v1.0.0-rc", main, nil)
	require.NoError(t, err)
	annotated, err := repo.CreateTag("v1.0.0", main, &git.CreateTagOptions{
		Tagger:  signature,
		Message: "v1.0.0",
	})
	require.NoError(t, err)
	_, err = repo.CreateTag("nested-v1.0.0", annotated.Hash(), &git.CreateTagOptions{
		Tagger:  signature,
		Message: "nested v1.0.0",
	})
	require.NoError(t, err)

	sideBranch := plumbing.NewBranchReferenceName("side")
	require.NoError(t, worktree.Checkout(&git.CheckoutOptions{
		Branch: sideBranch,
		Hash:   base,
		Create: true,
	}))
	side := commitEmpty(t, worktree, signature, "side")

	mergeHash := commitWithParents(t, repo, signature, "merge side", main, side)
	_, err = repo.CreateTag("v1.1.0", mergeHash, &git.CreateTagOptions{
		Tagger:  signature,
		Message: "v1.1.0",
	})
	require.NoError(t, err)

	for _, from := range []string{"v1.0.0-rc", "v1.0.0", "nested-v1.0.0"} {
		t.Run(from, func(t *testing.T) {
			require.Equal(t, []string{"side"}, processTitles(t, from, "v1.1.0"))
		})
	}
}

func Test_gitService_Process_prefersTagOverAbbreviatedHash(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	first := commitEmpty(t, worktree, signature, "first")
	commitEmpty(t, worktree, signature, "second")
	third := commitEmpty(t, worktree, signature, "third")

	// the tag name is also a valid abbreviation for the third commit
	ambiguous := third.String()[:4]
	_, err := repo.CreateTag(ambiguous, first, nil)
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"second", "third"}, processTitles(t, ambiguous, third.String()))
}

func Test_gitService_Process_stopsAtShallowBoundary(t *testing.T) {
	repo, _, signature := newTestRepository(t)
	unfetched := plumbing.NewHash("1111111111111111111111111111111111111111")
	boundary := commitWithParents(t, repo, signature, "boundary", unfetched)
	from := commitWithParents(t, repo, signature, "from", boundary)
	to := commitWithParents(t, repo, signature, "to", from)
	require.NoError(t, repo.Storer.SetShallow([]plumbing.Hash{boundary}))

	require.ElementsMatch(t, []string{"to"}, processTitles(t, from.String(), to.String()))
}

func Test_gitService_Process_keepsShallowParentReachableViaMerge(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	unrelated := commitEmpty(t, worktree, signature, "unrelated")
	unfetched := plumbing.NewHash("1111111111111111111111111111111111111111")
	// shared is also reachable through the other side of the merge
	shared := commitWithParents(t, repo, signature, "shared", unfetched)
	boundary := commitWithParents(t, repo, signature, "boundary", shared)
	other := commitWithParents(t, repo, signature, "other", shared)
	merge := commitWithParents(t, repo, signature, "merge", boundary, other)
	require.NoError(t, repo.Storer.SetShallow([]plumbing.Hash{shared, boundary}))

	require.ElementsMatch(t, []string{
		"shared", "boundary", "other",
	}, processTitles(t, unrelated.String(), merge.String()))
}

func Test_gitService_convertToChangeItem_pullLookup(t *testing.T) {
	const derivedPullURL = "https://github.com/owner/repo/pull/12"
	tests := []struct {
		name      string
		status    int
		body      string
		author    string
		authorURL string
		pullURL   string
	}{
		{
			name:    "keeps commit details when lookup fails",
			status:  http.StatusUnauthorized,
			body:    `{"message": "Bad credentials"}`,
			author:  "dev",
			pullURL: derivedPullURL,
		},
		{
			name:    "keeps commit author when pull request has no user",
			status:  http.StatusOK,
			body:    `{"html_url": "https://example.com/pull/12", "user": null}`,
			author:  "dev",
			pullURL: "https://example.com/pull/12",
		},
		{
			name:      "uses pull request details when lookup succeeds",
			status:    http.StatusOK,
			body:      `{"html_url": "https://example.com/pull/12", "user": {"login": "octocat", "html_url": "https://example.com/octocat"}}`,
			author:    "octocat",
			authorURL: "https://example.com/octocat",
			pullURL:   "https://example.com/pull/12",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			client := github.NewClient(server.Client())
			baseURL, err := url.Parse(server.URL + "/")
			require.NoError(t, err)
			client.BaseURL = baseURL

			s := &gitService{
				contextual: newContextual(client),
				config:     &model.Config{Owner: "owner", Repo: "repo"},
			}
			commit := &object.Commit{Author: object.Signature{Name: "dev"}, Message: "Fix a bug (#12)"}
			background := context.Background()
			ciChan := make(chan *model.ChangeItem, 1)
			var wg sync.WaitGroup
			wg.Add(1)
			s.convertToChangeItem(commit, ciChan, &wg, &background)
			wg.Wait()
			close(ciChan)

			ci := <-ciChan
			require.NotNil(t, ci)
			require.Equal(t, tt.author, ci.Author())
			require.Equal(t, tt.authorURL, ci.AuthorURL())
			require.Equal(t, tt.pullURL, ci.PullURL())
		})
	}
}

func Test_gitService_Process_resolvesRevisions(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	first := commitEmpty(t, worktree, signature, "first")
	second := commitEmpty(t, worktree, signature, "second")
	third := commitEmpty(t, worktree, signature, "third")

	branch := plumbing.NewBranchReferenceName("feature")
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(branch, second)))

	// git stores the tag "feature/x" as file .git/refs/tags/feature/x, so .git/refs/tags/feature is a directory.
	// tags are looked up before branches, so resolving "feature" finds that directory first. It must be treated as
	// "no such tag" and fall through to the branch, rather than fail.
	_, err := repo.CreateTag("feature/x", first, nil)
	require.NoError(t, err)

	// this tag points to the third commit, but is named after the first 4 characters of the first commit's hash.
	// git accepts abbreviated hashes of 4 or more characters, so the name could mean either commit. The tag must win.
	// no idea why people would do this, maybe referencing a commit for a hotfix which may or may not integrate back to main?
	// it's an extreme edge case, but needs to be covered/tested anyway.
	hashLikeTag := first.String()[:4]
	_, err = repo.CreateTag(hashLikeTag, third, nil)
	require.NoError(t, err)
	annotated, err := repo.CreateTag("annotated", second, &git.CreateTagOptions{
		Tagger: signature, Message: "annotated",
	})
	require.NoError(t, err)
	_, err = repo.CreateTag("nested", annotated.Hash(), &git.CreateTagOptions{Tagger: signature, Message: "nested"})
	require.NoError(t, err)

	tests := []struct {
		name     string
		from     string
		to       string
		expected []string
	}{
		{"branch from", "feature", "HEAD", []string{"third"}},
		{"branch to", first.String(), "feature", []string{"second"}},
		{"commit hashes", first.String(), third.String(), []string{"second", "third"}},
		{"abbreviated hashes", first.String()[:10], third.String()[:10], []string{"second", "third"}},
		{"expressions", "HEAD~2", "HEAD^", []string{"second"}},
		{"expression on hash-like tag", hashLikeTag + "~1", "HEAD", []string{"third"}},
		{"nested tag to", first.String(), "nested", []string{"second"}},
		{"qualified nested tag", "refs/tags/nested", "HEAD", []string{"third"}},
		{"partially qualified nested tag", "tags/nested", "HEAD", []string{"third"}},
		{"expression on nested tag", "nested~1", "HEAD", []string{"second", "third"}},
		{"expression on qualified nested tag", "refs/tags/nested^", "HEAD", []string{"second", "third"}},
		{"same revision", "HEAD", "HEAD", []string{}},
		{"same commit via different revisions", "nested", "feature", []string{}},
		{"from is a descendant of to", "HEAD", first.String(), []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ElementsMatch(t, tt.expected, processTitles(t, tt.from, tt.to))
		})
	}
}

// Here, "from" and "to" diverge, so walking back from "to" never meets "from":
//
//	base --- diverged (from)
//	    \
//	     to
//
// We only want "to" to be reported here
func Test_gitService_Process_excludesHistorySharedWithDivergedFrom(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	base := commitEmpty(t, worktree, signature, "base")
	from := commitWithParents(t, repo, signature, "diverged", base)
	to := commitWithParents(t, repo, signature, "to", base)

	require.ElementsMatch(t, []string{"to"}, processTitles(t, from.String(), to.String()))
}

// The side branch starts before from, and is merged after it:
//
//	root --- base --- from --- second --- third --- merge (to)
//	             \                                 /
//	              side ----------------------------
//
// Walking backward from merge, base is 2 steps (via side branch) but 3 steps (via root branch). If we were to stop
// as soon as we see "from", we'd miss some commits.
func Test_gitService_Process_excludesOlderCommitsReachedViaSideBranch(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	root := commitEmpty(t, worktree, signature, "root")
	base := commitWithParents(t, repo, signature, "base", root)
	from := commitWithParents(t, repo, signature, "from", base)
	second := commitWithParents(t, repo, signature, "second", from)
	third := commitWithParents(t, repo, signature, "third", second)
	side := commitWithParents(t, repo, signature, "side", base)
	merge := commitWithParents(t, repo, signature, "merge", third, side)

	require.ElementsMatch(t, []string{"second", "third", "side"}, processTitles(t, from.String(), merge.String()))
}

func Test_gitService_Process_returnsErrors(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	commit := commitEmpty(t, worktree, signature, "commit")
	commitObject, err := repo.CommitObject(commit)
	require.NoError(t, err)
	_, err = repo.CreateTag("light-tree", commitObject.TreeHash, nil)
	require.NoError(t, err)
	_, err = repo.CreateTag("annotated-tree", commitObject.TreeHash, &git.CreateTagOptions{
		Tagger: signature, Message: "tree",
	})
	require.NoError(t, err)
	// an unlisted fake parent makes this commit corrupt rather than shallow. the shallow case would still pass without error.
	broken := commitWithParents(t, repo, signature, "broken", plumbing.NewHash("1111111111111111111111111111111111111111"))

	tests := []struct {
		name     string
		revision string
		expected error
	}{
		{"missing revision", "missing", plumbing.ErrReferenceNotFound},
		{"expression on missing revision", "missing~1", plumbing.ErrReferenceNotFound},
		{"suffix without a revision", "~1", plumbing.ErrReferenceNotFound},
		{"lightweight tag of a tree", "light-tree", object.ErrUnsupportedObject},
		{"annotated tag of a tree", "annotated-tree", object.ErrUnsupportedObject},
		{"missing parent", broken.String(), plumbing.ErrObjectNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name+" as from", func(t *testing.T) {
			_, err := processRange(t, tt.revision, "HEAD")
			require.ErrorIs(t, err, tt.expected)
		})
		t.Run(tt.name+" as to", func(t *testing.T) {
			_, err := processRange(t, "HEAD", tt.revision)
			require.ErrorIs(t, err, tt.expected)
		})
	}
}

// Linked worktrees (see https://git-scm.com/docs/git-worktree) are becoming more common with agentic AI tools, which use
// them to work on several branches at once. Their .git is a file pointing to the main repository, not a directory.
// This is an edge case, allowing changelogs to be documented across those worktrees.
func Test_gitService_Process_supportsLinkedWorktree(t *testing.T) {
	repo, worktree, signature := newTestRepository(t)
	first := commitEmpty(t, worktree, signature, "first")
	second := commitEmpty(t, worktree, signature, "second")
	commitEmpty(t, worktree, signature, "third")
	_, err := repo.CreateTag("v1", first, nil)
	require.NoError(t, err)

	// go-git can't create linked worktrees, so write the same files as `git worktree add --detach`
	linked := t.TempDir()
	gitDir := filepath.Join(worktree.Filesystem.Root(), ".git", "worktrees", "linked")
	require.NoError(t, os.MkdirAll(gitDir, 0o755))
	for path, content := range map[string]string{
		filepath.Join(linked, ".git"):      "gitdir: " + gitDir,
		filepath.Join(gitDir, "gitdir"):    filepath.Join(linked, ".git"),
		filepath.Join(gitDir, "commondir"): "../..",
		filepath.Join(gitDir, "HEAD"):      second.String(),
	} {
		require.NoError(t, os.WriteFile(path, []byte(content+"\n"), 0o600))
	}
	t.Chdir(linked)

	// HEAD belongs to the linked worktree, while tags and branches are shared
	require.ElementsMatch(t, []string{"second"}, processTitles(t, "v1", "HEAD"))
	require.ElementsMatch(t, []string{"second", "third"}, processTitles(t, "v1", "master"))
}

func newTestRepository(t *testing.T) (*git.Repository, *git.Worktree, *object.Signature) {
	t.Helper()

	repo, err := git.PlainInit(t.TempDir(), false)
	require.NoError(t, err)
	worktree, err := repo.Worktree()
	require.NoError(t, err)
	signature := &object.Signature{
		Name:  "dev",
		Email: "dev@example.com",
		When:  time.Unix(1583008420, 0),
	}
	t.Chdir(worktree.Filesystem.Root())

	return repo, worktree, signature
}

func commitEmpty(t *testing.T, worktree *git.Worktree, signature *object.Signature, message string) plumbing.Hash {
	t.Helper()

	hash, err := worktree.Commit(message, &git.CommitOptions{
		Author:            signature,
		AllowEmptyCommits: true,
	})
	require.NoError(t, err)
	return hash
}

// commitWithParents writes the commit object directly, because worktree.Commit rejects parents which don't exist.
func commitWithParents(t *testing.T, repo *git.Repository, signature *object.Signature, message string, parents ...plumbing.Hash) plumbing.Hash {
	t.Helper()

	commit := &object.Commit{
		Author:       *signature,
		Committer:    *signature,
		Message:      message,
		TreeHash:     plumbing.NewHash("4b825dc642cb6eb9a060e54bf8d69288fbee4904"), // git's well-known empty tree
		ParentHashes: parents,
	}
	encoded := repo.Storer.NewEncodedObject()
	require.NoError(t, commit.Encode(encoded))
	hash, err := repo.Storer.SetEncodedObject(encoded)
	require.NoError(t, err)
	return hash
}

func processTitles(t *testing.T, from, to string) []string {
	t.Helper()

	titles, err := processRange(t, from, to)
	require.NoError(t, err)
	return titles
}

// processRange returns the error from Process, for tests which expect one. Otherwise, use processTitles.
func processRange(t *testing.T, from, to string) ([]string, error) {
	t.Helper()

	background := context.Background()
	ciChan := make(chan *model.ChangeItem, 16)
	var wg sync.WaitGroup
	store := NewLocalGitService().
		WithClient(nil).
		WithConfig(&model.Config{Owner: "owner", Repo: "repo"})

	err := store.Process(&background, &wg, ciChan, from, to)
	wg.Wait()
	close(ciChan)

	titles := make([]string, 0)
	for item := range ciChan {
		titles = append(titles, item.Title())
	}
	return titles, err
}
