# Repository guidance

## Overview

This project generates a changelog from the commits between two Git revisions.
`Changelog.Generate` reads commits from one of two `service.Store`
implementations:

- `service/github_service.go`: the default, using GitHub's compare API.
- `service/local_git_service.go`: used with `--local`, reading the repository in
  the current directory with go-git.

`GITHUB_TOKEN` must be set for both. Local mode still queries the GitHub API for
commits whose title references a pull request.

## Store.Process contract

- Call `wg.Add(1)` before starting each goroutine, and `wg.Done()` when it ends.
- Send items to `ciChan` only from those goroutines. The channel is unbuffered
  and is not read until `Process` returns, so sending directly will deadlock.
- Do not close `ciChan`.
- Return errors; do not turn a failure into a partial or empty changelog.

## Local Git behavior

Git is the source of truth. Define the expected result with `git rev-list`
before changing `service/local_git_service.go`.

Resolving endpoints:

- `from` and `to` are revisions: a tag, commit, branch, or expression such as
  `HEAD~1`.
- Tag names take precedence over abbreviated hashes.
- Peel annotated tags, including nested ones, to the commit. A tag object's hash
  is not a commit hash.
- Reject tags which point to anything other than a commit.

Selecting commits:

- The range is `from..to`: commits reachable from `to`, minus all commits
  reachable from `from`. `from` is exclusive and `to` is inclusive.
- History is not linear. Never end the traversal because `from` was seen; that
  drops merged side branches and can include commits older than `from`.
- Merge commits are filtered out after selection.
- In a shallow clone, history ends at parents which were not fetched. This is
  not an error, but any other missing object is.

## Tests

Put local Git behavior tests in `service/`, not `cmd/`. Name tests for unexported
types `Test_<type>_<method>_<behavior>`.

Assert the full expected set of commits, not a count. A linear history does not
prove that range selection is correct. Changes to local behavior should cover
the affected cases from this list:

- Lightweight, annotated, and nested tags, at both endpoints.
- Branch, commit, and expression revisions.
- A tag whose name is also an abbreviated commit hash.
- A side branch merged after `from`.
- A `from` which is not an ancestor of `to`.
- `from == to`, which is an empty range.
- Shallow clones and linked worktrees.
- Errors: missing revisions, tags pointing to non-commits, missing objects.

## Validation

Compare local results with Git:

```sh
git rev-list --no-merges from..to
```

Run:

```sh
go test -race ./...
golangci-lint run ./...
```
