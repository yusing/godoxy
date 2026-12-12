package watcher

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/fsnotify/fsnotify"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	watcherEvents "github.com/yusing/godoxy/internal/watcher/events"
	"github.com/yusing/goutils/task"
)

const watcherChannelCapacity = 10

type DirWatcher struct {
	zerolog.Logger

	dir string
	w   *fsnotify.Watcher

	fwMap map[string][]*fileSubscription
	mu    sync.Mutex

	eventCh          chan Event
	errCh            chan error
	eventSubscribers atomic.Int64

	task *task.Task
}

// NewDirectoryWatcher returns a DirWatcher instance.
//
// The DirWatcher watches the given directory for file system events.
// Currently, only events on files directly in the given directory are watched, not
// recursively.
//
// Note that the returned DirWatcher is not ready to use until the goroutine
// started by NewDirectoryWatcher has finished.
func NewDirectoryWatcher(parent task.Parent, dirPath string) *DirWatcher {
	//! subdirectories are not watched
	w, err := fsnotify.NewWatcher()
	if err != nil {
		log.Panic().Err(err).Msg("unable to create fs watcher")
	}
	if err = w.Add(dirPath); err != nil {
		log.Panic().Err(err).Msg("unable to create fs watcher")
	}
	helper := &DirWatcher{
		Logger: log.With().
			Str("type", "dir").
			Str("path", dirPath).
			Logger(),
		dir:     dirPath,
		w:       w,
		fwMap:   make(map[string][]*fileSubscription),
		eventCh: make(chan Event, watcherChannelCapacity),
		errCh:   make(chan error, watcherChannelCapacity),
		task:    parent.Subtask("dir_watcher("+dirPath+")", true),
	}
	go helper.start()
	return helper
}

var _ Watcher = (*DirWatcher)(nil)

// Watch implements the Watcher interface.
func (h *DirWatcher) Watch(parent task.Parent) Stream {
	h.eventSubscribers.Add(1)
	parent.OnCancel("remove directory watcher subscriber", func() {
		h.eventSubscribers.Add(-1)
	})
	return Stream{Events: h.eventCh, Errors: h.errCh, Ready: Ready()}
}

func (h *DirWatcher) Add(relPath string) Watcher {
	return &fileWatcher{dir: h, relPath: relPath}
}

func (h *DirWatcher) cleanup() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.w.Close()
	close(h.eventCh)
	close(h.errCh)
	for _, subs := range h.fwMap {
		for _, sub := range subs {
			close(sub.events)
			close(sub.errors)
		}
	}
	h.fwMap = nil
	h.task.Finish(nil)
}

func (h *DirWatcher) start() {
	defer h.cleanup()

	for {
		select {
		case <-h.task.Context().Done():
			return
		case fsEvent, ok := <-h.w.Events:
			if !ok {
				return
			}
			// retrieve the watcher
			relPath := strings.TrimPrefix(fsEvent.Name, h.dir)
			relPath = strings.TrimPrefix(relPath, "/")

			if len(relPath) > 0 && relPath[0] == '.' { // hidden file
				continue
			}

			msg := Event{
				Type:      watcherEvents.EventTypeFile,
				ActorName: relPath,
			}
			switch {
			case fsEvent.Has(fsnotify.Write):
				msg.Action = watcherEvents.ActionFileWritten
			case fsEvent.Has(fsnotify.Create):
				msg.Action = watcherEvents.ActionFileCreated
			case fsEvent.Has(fsnotify.Remove):
				msg.Action = watcherEvents.ActionFileDeleted
			case fsEvent.Has(fsnotify.Rename):
				msg.Action = watcherEvents.ActionFileRenamed
			default: // ignore other events
				continue
			}

			if !h.dispatchEvent(relPath, msg) {
				return
			}
		case err, ok := <-h.w.Errors:
			if !ok || errors.Is(err, fsnotify.ErrClosed) {
				// closed manually?
				return
			}
			if !h.dispatchError(err) {
				return
			}
		}
	}
}

func (h *DirWatcher) dispatchEvent(relPath string, msg Event) bool {
	if h.eventSubscribers.Load() > 0 {
		select {
		case h.eventCh <- msg:
			h.Debug().Msg("sent event to directory watcher")
		case <-h.task.Context().Done():
			return false
		}
	}

	h.mu.Lock()
	subs := slices.Clone(h.fwMap[relPath])
	h.mu.Unlock()
	for _, sub := range subs {
		select {
		case sub.events <- msg:
		case <-sub.done:
		case <-h.task.Context().Done():
			return false
		}
	}
	return true
}

func (h *DirWatcher) dispatchError(err error) bool {
	if h.eventSubscribers.Load() == 0 {
		return true
	}

	select {
	case h.errCh <- err:
	case <-h.task.Context().Done():
		return false
	}
	return true
}
