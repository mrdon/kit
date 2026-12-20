package scheduler

import (
	"context"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
)

// stampProbe is a runner that records the key stamp on the ctx it is run with.
type stampProbe struct {
	got     anthropic.KeyInfo
	stamped bool
}

func (*stampProbe) JobType() string { return "test_stamp_probe" }

func (p *stampProbe) Run(ctx context.Context, _ *models.Job) error {
	p.got, p.stamped = anthropic.StampedKey(ctx)
	return nil
}

// Every claimed job, whatever its runner, is dispatched with its tenant's
// Anthropic key stamped on the context; so is a job run by hand.
func TestDispatch_StampsTheJobsTenantKey(t *testing.T) {
	keyed := newRegistryFixture(t)
	plain := newRegistryFixture(t)
	enc := llmkeystest.Encryptor(t)
	keyed.sched.enc, plain.sched.enc = enc, enc

	var createdBy = func(f *registryFixture) models.User {
		u, err := models.GetOrCreateUser(f.ctx, f.pool, f.tenant.ID, "U_stamp", "Stamp Tester", "")
		if err != nil {
			t.Fatalf("creating user: %v", err)
		}
		return *u
	}
	llmkeystest.StoreKey(t, keyed.pool, enc, keyed.tenant.ID, createdBy(keyed).ID, "sk-ant-fake-tenant-6363")

	probe := &stampProbe{}
	RegisterJobRunner(probe)
	t.Cleanup(func() { ClearJobRunnerForTest(probe.JobType()) })
	job := func(f *registryFixture) *models.Job {
		return &models.Job{TenantID: f.tenant.ID, JobType: models.JobType(probe.JobType())}
	}
	wantKeyed := anthropic.KeyInfo{Source: anthropic.KeySourceTenant, Suffix: "6363", TenantID: keyed.tenant.ID}
	wantPlain := anthropic.KeyInfo{Source: anthropic.KeySourceGlobal}

	keyed.sched.dispatchTask(keyed.ctx, job(keyed))
	if !probe.stamped || probe.got != wantKeyed {
		t.Errorf("dispatchTask for a tenant with a key: stamp = %+v (stamped %v), want %+v", probe.got, probe.stamped, wantKeyed)
	}
	*probe = stampProbe{}
	plain.sched.dispatchTask(plain.ctx, job(plain))
	if !probe.stamped || probe.got != wantPlain {
		t.Errorf("dispatchTask for a tenant without a key: stamp = %+v (stamped %v), want %+v", probe.got, probe.stamped, wantPlain)
	}

	// RunJobNow is the manual trigger (run_job): it has no scheduler to
	// take a pool from, so it uses the process defaults.
	llmkeystest.Configure(t, keyed.pool, enc)
	*probe = stampProbe{}
	if err := RunJobNow(keyed.ctx, job(keyed)); err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if !probe.stamped || probe.got != wantKeyed {
		t.Errorf("RunJobNow: stamp = %+v (stamped %v), want %+v", probe.got, probe.stamped, wantKeyed)
	}
}
