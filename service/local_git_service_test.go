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
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"

	"github.com/jimschubert/changelog/model"
)

func Test_gitService_Process_tags(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	assert.NoError(t, err)
	worktree, err := repo.Worktree()
	assert.NoError(t, err)

	signature := &object.Signature{Name: "dev", Email: "dev@example.com", When: time.Unix(1583008420, 0)}
	commitAndTag := func(message string, version string) {
		hash, err := worktree.Commit(message, &git.CommitOptions{Author: signature, AllowEmptyCommits: true})
		assert.NoError(t, err)
		_, err = repo.CreateTag("light-"+version, hash, nil)
		assert.NoError(t, err)
		_, err = repo.CreateTag("annotated-"+version, hash, &git.CreateTagOptions{Tagger: signature, Message: version})
		assert.NoError(t, err)
	}
	commitAndTag("first", "v1")
	commitAndTag("second", "v2")
	commitAndTag("third", "v3")
	t.Chdir(dir)

	tests := []struct {
		name string
		from string
		to   string
	}{
		{"lightweight tags", "light-v1", "light-v3"},
		{"annotated tags", "annotated-v1", "annotated-v3"},
		{"annotated from, lightweight to", "annotated-v1", "light-v3"},
		{"lightweight from, annotated to", "light-v1", "annotated-v3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			background := context.Background()
			ciChan := make(chan *model.ChangeItem, 3)
			wg := sync.WaitGroup{}
			s := NewLocalGitService().WithClient(nil).WithConfig(&model.Config{Owner: "owner", Repo: "repo"})

			assert.NoError(t, s.Process(&background, &wg, ciChan, tt.from, tt.to))
			wg.Wait()
			close(ciChan)

			var titles []string
			for ci := range ciChan {
				titles = append(titles, ci.Title())
			}
			assert.ElementsMatch(t, []string{"second", "third"}, titles)
		})
	}
}
