package watcher

import (
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	watcherEvents "github.com/yusing/godoxy/internal/watcher/events"
	"github.com/yusing/goutils/task"
)

func TestDirWatcherDispatchesToFileWatcherWithoutDirectorySubscriber(t *testing.T) {
	const relPath = "config.yml"

	fileEvents := make(chan Event, watcherChannelCapacity+1)
	dirEvents := make(chan Event, watcherChannelCapacity)
	watcherTask := task.GetTestTask(t).Subtask("dir_watcher", true)
	t.Cleanup(func() {
		watcherTask.FinishAndWait(nil)
	})

	w := &DirWatcher{
		Logger:  zerolog.Nop(),
		fwMap:   map[string][]*fileSubscription{relPath: {{events: fileEvents}}},
		eventCh: dirEvents,
		task:    watcherTask,
	}

	event := Event{
		Type:      watcherEvents.EventTypeFile,
		Action:    watcherEvents.ActionFileWritten,
		ActorName: relPath,
	}

	for range watcherChannelCapacity + 1 {
		require.True(t, w.dispatchEvent(relPath, event))
	}

	require.Empty(t, dirEvents)
	for range watcherChannelCapacity + 1 {
		require.Equal(t, event, <-fileEvents)
	}
}

func TestCanceledFileWatcherDoesNotBlockReloads(t *testing.T) {
	parent := task.GetTestTask(t)
	w := NewDirectoryWatcher(parent, t.TempDir())
	provider := parent.Subtask("provider", false)
	file := w.Add("routes.yml")
	old := file.Watch(provider)
	config := w.Add("config.yml").Watch(parent)
	for range watcherChannelCapacity {
		require.True(t, w.dispatchEvent("routes.yml", Event{ActorName: "old"}))
	}

	done := make(chan bool, 1)
	go func() {
		done <- w.dispatchEvent("routes.yml", Event{ActorName: "pending"}) &&
			w.dispatchEvent("config.yml", Event{ActorName: "config"})
	}()
	provider.FinishAndWait(nil)
	select {
	case ok := <-done:
		require.True(t, ok)
	case <-time.After(time.Second):
		<-old.Events
		<-done
		t.Fatal("removed provider blocked config reload")
	}
	require.Equal(t, "config", (<-config.Events).ActorName)
	current := file.Watch(parent)
	require.True(t, w.dispatchEvent("routes.yml", Event{ActorName: "new"}))
	require.Equal(t, "new", (<-current.Events).ActorName)
}
