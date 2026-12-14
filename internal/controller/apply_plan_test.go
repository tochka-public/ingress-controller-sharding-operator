package controller

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

// A plan created on demand must start cold. Stamping it with the current time
// reads as "this shard was just applied to", so the first object to reach a
// shard nothing has been applied to yet pays a full shardUpdateCooldown before
// anything is created.
func TestApplyPlanForCreatesColdPlan(t *testing.T) {
	g := NewWithT(t)

	r := newTestShardedHTTPProxyReconciler(t, newMigratingShardedHTTPProxy())

	ap := r.applyPlanFor("class-with-no-plan")

	g.Expect(ap.lastCreating.IsZero()).To(BeTrue())
	g.Expect(r.NextApplyTime).To(HaveKey("class-with-no-plan"))
}

// applyRateLimit hands out apply slots by moving the shard clock one
// shardUpdateCooldown into the future per object and never moves it back, so a
// shard every object of a class shares accumulates a queue as long as the
// object count. Past the horizon that queue stops being rate limiting and
// becomes an outage: the tail is scheduled hours out and updates never land.
func TestApplyPlanForBoundsTheBacklog(t *testing.T) {
	g := NewWithT(t)

	r := newTestShardedHTTPProxyReconciler(t, newMigratingShardedHTTPProxy())
	backlog := time.Minute
	r.MaxApplyBacklog = &backlog
	r.NextApplyTime["busy"] = &applyPlan{
		lastCreating: time.Now().Add(time.Hour),
		lastDeleting: time.Now().Add(time.Hour),
	}

	ap := r.applyPlanFor("busy")

	g.Expect(time.Until(ap.lastCreating)).To(BeNumerically("<=", backlog))
	g.Expect(time.Until(ap.lastDeleting)).To(BeNumerically("<=", backlog))
}
