package watcher

import (
	"slices"

	"github.com/yusing/goutils/task"
)

type fileWatcher struct {
	dir     *DirWatcher
	relPath string
}

type fileSubscription struct {
	events chan Event
	errors chan error
	done   <-chan struct{}
}

var _ Watcher = (*fileWatcher)(nil)

// Watch implements the Watcher interface.
func (fw *fileWatcher) Watch(parent task.Parent) Stream {
	sub := &fileSubscription{
		events: make(chan Event, watcherChannelCapacity),
		errors: make(chan error, watcherChannelCapacity),
		done:   parent.Context().Done(),
	}
	stream := Stream{Events: sub.events, Errors: sub.errors, Ready: Ready()}
	dir, path := fw.dir, fw.relPath
	dir.mu.Lock()
	defer dir.mu.Unlock()
	if dir.fwMap == nil {
		close(sub.events)
		close(sub.errors)
		return stream
	}

	dir.fwMap[path] = append(dir.fwMap[path], sub)
	parent.OnCancel("remove file watcher subscriber", func() {
		dir.mu.Lock()
		defer dir.mu.Unlock()
		subs := dir.fwMap[path]
		if i := slices.Index(subs, sub); i >= 0 {
			if len(subs) == 1 {
				delete(dir.fwMap, path)
			} else {
				dir.fwMap[path] = slices.Delete(subs, i, i+1)
			}
		}
	})
	return stream
}
