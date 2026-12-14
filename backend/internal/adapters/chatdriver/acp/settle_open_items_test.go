package acp

import (
	"runtime"
	"strconv"
	"sync"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestSettleOpenItemsSnapshotsTurnMapsBeforeEmitting(t *testing.T) {
	conv := &conversation{
		events:         make(chan ports.ChatEvent, eventBuffer),
		messages:       make(map[string]string),
		thoughts:       make(map[string]string),
		nestedMessages: make(map[string]nestedMessageState),
		tools:          make(map[string]*toolState),
	}

	stopDrain := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case <-stopDrain:
				return
			case <-conv.events:
			}
		}
	}()

	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		for i := 0; i < 256; i++ {
			id := strconv.Itoa(i)
			conv.mu.Lock()
			conv.messages[id] = id
			conv.thoughts[id] = id
			conv.nestedMessages[id] = nestedMessageState{text: id, parentID: "parent"}
			tool := conv.tools["tool"]
			if tool == nil {
				tool = &toolState{id: "tool"}
				conv.tools[tool.id] = tool
			}
			tool.title = id
			tool.status = acpsdk.ToolCallStatusPending
			conv.mu.Unlock()
			runtime.Gosched()
		}
	}()
	go func() {
		defer workers.Done()
		<-start
		for i := 0; i < 64; i++ {
			conv.settleOpenItems("turn")
			runtime.Gosched()
		}
	}()
	close(start)
	workers.Wait()
	close(stopDrain)
	<-drainDone
}
