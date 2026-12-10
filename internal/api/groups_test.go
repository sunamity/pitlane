package api

import "testing"

func TestGroupState(t *testing.T) {
	j := func(shard int, state string) Job { return Job{Shard: shard, State: state} }
	for _, c := range []struct {
		name string
		jobs []Job
		n    int
		want string
	}{
		{"none yet", nil, 2, StateQueued},
		{"missing shard", []Job{j(1, StatePassed)}, 2, StateQueued},
		{"all queued", []Job{j(1, StateQueued), j(2, StateQueued)}, 2, StateQueued},
		{"one running", []Job{j(1, StateRunning), j(2, StateQueued)}, 2, StateRunning},
		{"one done, one waiting", []Job{j(1, StatePassed), j(2, StateQueued)}, 2, StateRunning},
		{"all passed", []Job{j(1, StatePassed), j(2, StatePassed)}, 2, StatePassed},
		{"failed with one still running", []Job{j(1, StateFailed), j(2, StateRunning)}, 2, StateRunning},
		{"failed", []Job{j(1, StateFailed), j(2, StatePassed)}, 2, StateFailed},
		{"error", []Job{j(1, StateError), j(2, StatePassed)}, 2, StateFailed},
		{"lost", []Job{j(1, StateLost), j(2, StatePassed)}, 2, StateFailed},
		{"failed and cancelled", []Job{j(1, StateFailed), j(2, StateCancelled)}, 2, StateFailed},
		{"cancelled", []Job{j(1, StateCancelled), j(2, StatePassed)}, 2, StateCancelled},
	} {
		if got := GroupState(c.jobs, c.n); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestLatestShards(t *testing.T) {
	got := LatestShards([]Job{{ID: "a", Seq: 1, Shard: 2}, {ID: "b", Seq: 2, Shard: 1}, {ID: "c", Seq: 3, Shard: 2}})
	if len(got) != 2 || got[0].ID != "b" || got[1].ID != "c" {
		t.Fatalf("%+v", got)
	}
	if (Job{Shard: 2, Shards: 4}).ShardLabel() != "2/4" || (Job{}).ShardLabel() != "" {
		t.Fatal("ShardLabel")
	}
	if !IsGroupID("gabc") || IsGroupID("jabc") {
		t.Fatal("IsGroupID")
	}
}
