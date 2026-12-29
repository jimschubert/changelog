// Copyright 2020-2026 Jim Schubert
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
	"errors"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-github/v29/github"
	log "github.com/sirupsen/logrus"

	"github.com/jimschubert/changelog/model"
)

type gitService struct {
	contextual *Contextual
	config     *model.Config
}

func NewLocalGitService() Store {
	service := &gitService{}
	return service
}

func (s *gitService) WithClient(client *github.Client) Store {
	s.contextual = newContextual(client)
	return s
}

func (s *gitService) WithConfig(config *model.Config) Store {
	s.config = config
	return s
}

func (s *gitService) GetContextual() *Contextual {
	return s.contextual
}

//goland:noinspection ALL
func (s *gitService) Process(parentContext *context.Context, wg *sync.WaitGroup, ciChan chan *model.ChangeItem, from string, to string) error {
	wg.Add(1)
	defer wg.Done()

	contextual := s.contextual

	_, cancel := contextual.CreateContext(parentContext)
	defer cancel()

	dir, err := os.Getwd()
	if err != nil {
		log.WithFields(log.Fields{"error": err}).Error("Unable to determine current directory for repository.")
		return err
	}

	// a linked worktree keeps its refs and objects in the main repository (the "common dir")
	repo, err := git.PlainOpenWithOptions(dir, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		log.WithFields(log.Fields{"error": err}).Error("Unable to open current directory as a git repository.")
		return err
	}

	fromCommit, err := resolveCommit(repo, from)
	if err != nil {
		log.WithFields(log.Fields{"error": err, "from": from}).Error("Unable to resolve 'from' commit.")
		return err
	}

	toCommit, err := resolveCommit(repo, to)
	if err != nil {
		log.WithFields(log.Fields{"error": err, "to": to}).Error("Unable to resolve 'to' commit.")
		return err
	}

	missing, err := missingShallowParents(repo)
	if err != nil {
		log.WithFields(log.Fields{"error": err}).Error("Unable to determine shallow clone boundary.")
		return err
	}

	reachableFrom := make(map[plumbing.Hash]bool)
	err = object.NewCommitIterBSF(fromCommit, nil, missing).ForEach(func(commit *object.Commit) error {
		reachableFrom[commit.Hash] = true
		return nil
	})
	if err != nil {
		log.WithFields(log.Fields{"from": fromCommit.Hash.String()}).Error("Failed while processing 'from' history.")
		return err
	}

	// NewCommitIterBSF returns a CommitIter that walks the commit history,
	// starting at the given commit and visiting its parents in pre-order.
	err = object.NewCommitIterBSF(toCommit, reachableFrom, missing).ForEach(func(commit *object.Commit) error {
		wg.Add(1)
		go func(commit *object.Commit) {
			newContext, newCancel := contextual.CreateContext(parentContext)
			defer newCancel()
			s.convertToChangeItem(commit, ciChan, wg, &newContext)
		}(commit)
		return nil
	})

	if err != nil {
		log.WithFields(log.Fields{
			"from": fromCommit.Hash.String(),
			"to":   toCommit.Hash.String(),
		}).Error("Failed while processing commits.")
		return err
	}

	return nil
}

func (s *gitService) convertToChangeItem(commit *object.Commit, ch chan *model.ChangeItem, wg *sync.WaitGroup, ctx *context.Context) {
	defer wg.Done()

	// Early returns to reduce nesting
	if commit.NumParents() > 1 {
		return // Skip merge commits
	}

	if s.shouldExcludeViaRepositoryCommit(commit) {
		return
	}

	grouping := s.config.FindGroup(commit.Message)
	if s.config.ShouldExcludeByText(grouping) {
		return
	}

	// URL creation is duplicated with GetGitURLs, this could be moved elsewhere to reduce duplication
	gh := "https://github.com"
	if s.config.Enterprise != nil {
		gh = strings.TrimSuffix(*s.config.Enterprise, "/api")
	}
	baseURL, err := url.Parse(gh)
	if err != nil {
		log.WithFields(log.Fields{"error": err, "url": gh}).Warn("Unable to parse base URL for commit links")
		return
	}

	hash := commit.Hash.String()
	// Create a copy to avoid mutating the shared baseURL
	u := *baseURL
	u.Path = path.Join(u.Path, s.config.Owner, s.config.Repo, "commit", hash)
	commitLocation := u.String()
	t := &commit.Committer.When

	ci := &model.ChangeItem{
		AuthorRaw:        &commit.Author.Name,
		CommitMessageRaw: &commit.Message,
		DateRaw:          t,
		CommitHashRaw:    &hash,
		CommitURLRaw:     &commitLocation,
		GroupRaw:         grouping,
	}

	applyPullPropertiesChangeItem(ci)

	if !ci.IsPull() {
		ch <- ci
		return
	}

	pullId, e := ci.PullID()
	if e != nil {
		// In the unlikely case that an unexpected pull url is provided by GitHub API, just emit the change item
		ch <- ci
		return
	}

	pr, _ := strconv.Atoi(pullId)
	pullRequest, exclude := shouldExcludeViaPullAttributes(pr, s.contextual, ctx, s.config)
	if exclude {
		return
	}

	// the lookup may fail (e.g. offline or a bad token), in which case we keep the details from the commit
	if pullRequest != nil {
		ci.PullURLRaw = pullRequest.HTMLURL
		if user := pullRequest.GetUser(); user != nil {
			ci.AuthorURLRaw = user.HTMLURL
			ci.AuthorRaw = user.Login
		}
	}
	ch <- ci
}

func (s *gitService) shouldExcludeViaRepositoryCommit(commit *object.Commit) bool {
	if s.config == nil {
		return false
	}

	if len(s.config.Exclude) > 0 {
		title, _, _ := strings.Cut(commit.Message, "\n")
		return s.config.ShouldExcludeByText(&title)
	}

	return false
}

// resolveCommit resolves the name before any ~ or ^ suffix so nested tags are peeled first, as ResolveRevision cannot peel nested annotated tags.
func resolveCommit(repo *git.Repository, revision string) (*object.Commit, error) {
	name, suffix := revision, ""
	if i := strings.IndexAny(revision, "~^"); i >= 0 {
		name, suffix = revision[:i], revision[i:]
	}

	commit, err := resolveName(repo, name)
	if err != nil || suffix == "" {
		return commit, err
	}

	hash, err := repo.ResolveRevision(plumbing.Revision(commit.Hash.String() + suffix))
	if err != nil {
		return nil, err
	}
	return repo.CommitObject(*hash)
}

// resolveName tries exact tags first because Git does, and ResolveRevision
// prefers abbreviated hashes.
func resolveName(repo *git.Repository, name string) (*object.Commit, error) {
	tagName, qualified := strings.CutPrefix(name, "refs/tags/")
	if !qualified {
		tagName = strings.TrimPrefix(name, "tags/")
	}

	ref, err := repo.Tag(tagName)
	if err == nil {
		return peelCommit(repo, ref.Hash())
	}
	if !errors.Is(err, git.ErrTagNotFound) {
		return nil, err
	}

	hash, err := repo.ResolveRevision(plumbing.Revision(name))
	if err != nil {
		return nil, err
	}
	return repo.CommitObject(*hash)
}

// missingShallowParents returns unfetched parents at shallow-clone boundaries.
// Existing parents remain traversable because another graph path may reach them.
func missingShallowParents(repo *git.Repository) ([]plumbing.Hash, error) {
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return nil, err
	}

	var missing []plumbing.Hash
	for _, hash := range shallow {
		commit, err := repo.CommitObject(hash)
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, parent := range commit.ParentHashes {
			err := repo.Storer.HasEncodedObject(parent)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				missing = append(missing, parent)
			} else if err != nil {
				return nil, err
			}
		}
	}
	return missing, nil
}

// peelCommit recursively resolves an annotated tag to its target commit.
func peelCommit(repo *git.Repository, hash plumbing.Hash) (*object.Commit, error) {
	encoded, err := repo.Storer.EncodedObject(plumbing.AnyObject, hash)
	if err != nil {
		return nil, err
	}

	switch encoded.Type() {
	case plumbing.CommitObject:
		return object.DecodeCommit(repo.Storer, encoded)
	case plumbing.TagObject:
		tag, err := object.DecodeTag(repo.Storer, encoded)
		if err != nil {
			return nil, err
		}
		return peelCommit(repo, tag.Target)
	default:
		return nil, object.ErrUnsupportedObject
	}
}
