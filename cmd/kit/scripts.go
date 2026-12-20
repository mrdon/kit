package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/sandbox"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/scripts/scriptjobs"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// wireScripts points library scripts at the sandbox runners: inside an
// agent run a script executes in that run's sandbox, otherwise in a
// session of its own. Scheduled ones are script jobs in the function
// lane, with no model call. Nothing here runs a script on this machine;
// with no runner online a run fails and is recorded as failed.
func wireScripts(pool *pgxpool.Pool, svc *services.Services, sched *scheduler.Scheduler, enc *crypto.Encryptor) {
	services.SetScriptSandbox(agents.ScriptSandbox(sandbox.Default()))
	services.SetScriptRunHost(agents.ScriptRunHost())
	scriptjobs.Register(scriptjobs.Deps{
		Pool: pool, Svc: svc, Cards: cards.ServiceForGating(), Alerter: sched,
		SlackFor: func(_ context.Context, tenant *models.Tenant) (*kitslack.Client, error) {
			token, err := enc.Decrypt(tenant.BotToken)
			if err != nil {
				return nil, fmt.Errorf("decrypting bot token: %w", err)
			}
			return kitslack.NewClient(token), nil
		},
	})
}
