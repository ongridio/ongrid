package main

import (
	"context"
	"fmt"
	"log/slog"

	iambizauthz "github.com/ongridio/ongrid/internal/iam/biz/authz"
	iambizmembership "github.com/ongridio/ongrid/internal/iam/biz/membership"
	iambizorg "github.com/ongridio/ongrid/internal/iam/biz/org"
	iambizsso "github.com/ongridio/ongrid/internal/iam/biz/sso"
	iambizuser "github.com/ongridio/ongrid/internal/iam/biz/user"
	iamdatamembership "github.com/ongridio/ongrid/internal/iam/data/membership/store"
	iamdataorg "github.com/ongridio/ongrid/internal/iam/data/org/store"
	iamdatasso "github.com/ongridio/ongrid/internal/iam/data/sso"
	iamdatauser "github.com/ongridio/ongrid/internal/iam/data/user/sqlite"
	iamserver "github.com/ongridio/ongrid/internal/iam/server"
	iamservice "github.com/ongridio/ongrid/internal/iam/service"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/authzmw"
	"github.com/ongridio/ongrid/internal/pkg/config"
)

type iamModule struct {
	authzEnf   *iambizauthz.Enforcer
	userUC     *iambizuser.Usecase
	signer     *auth.Signer
	iamHandler *iamserver.Handler
	authzMW    *authzmw.Middleware
	// orgSvc 是 iam 的组织表读面（`SELECT * FROM orgs`）。
	//
	// 为什么必须带出模块：mechops 的 dom 就是 casbin 的 org id，而
	// `GET /permissions/domains` 与超管的 `permissions/me.doms` 要的就是
	// "全部组织"（O-14）。orgSvc 在 bootstrapIAM 里是局部变量，不带出来
	// 跨文件的 adapter 就拿不到 —— 那正是它退化成一个 `return nil, nil`
	// 桩、超管 doms 恒为 null 的原因。
	orgSvc *iambizorg.Service
}

func bootstrapIAM(rootCtx context.Context, cfg *config.Config, log *slog.Logger, storage *storageModule) (*iamModule, error) {
	// iam wiring.
	const insecureJWTSecret = "dev-insecure-secret-change-me"
	if cfg.JWT.Secret == insecureJWTSecret {
		log.Error("FATAL: ONGRID_JWT_SECRET is still the built-in default — refusing to start. Set a strong random secret (e.g. openssl rand -base64 32) in your environment.")
		return nil, fmt.Errorf("insecure JWT secret")
	}
	userRepo := iamdatauser.NewRepo(storage.db)
	signer := auth.NewSigner(cfg.JWT.Secret, cfg.JWT.AccessTTL, cfg.JWT.RefreshTTL)
	userUC := iambizuser.NewUsecase(userRepo, signer, log)

	if cfg.Admin.Email != "" && cfg.Admin.Password != "" {
		if err := userUC.BootstrapAdmin(rootCtx, cfg.Admin.Email, cfg.Admin.Password); err != nil {
			log.Error("bootstrap admin failed", slog.Any("err", err))
		} else {
			log.Info("admin bootstrap check complete")
		}
	} else {
		log.Warn("ONGRID_ADMIN_EMAIL / ONGRID_ADMIN_PASSWORD not set — no admin will be created on first run")
	}

	iamSvc := iamservice.New(userUC, log)
	iamHandler := iamserver.NewHandler(iamSvc, log)

	// iam Phase-1 enterprise scaffolding: orgs / memberships / casbin.
	// Boot order:
	//   1. Migrate existing admins to is_superuser=true (idempotent).
	//   2. Build casbin Enforcer + seed role policies.
	//   3. Build org / membership services with the casbin hook injected.
	//   4. Seed memberships once for installations predating organizations.
	//   5. Hydrate casbin g rules from current memberships.
	if err := userUC.EnsureSuperuser(rootCtx); err != nil {
		log.Error("iam: ensure superuser migration", slog.Any("err", err))
	}
	membershipRepo := iamdatamembership.NewRepo(storage.db)
	authzEnf, err := iambizauthz.New(storage.db, membershipRepo, log.With(slog.String("comp", "authz")))
	if err != nil {
		log.Error("iam: authz init", slog.Any("err", err))
		return nil, err
	}
	if err := authzEnf.SeedRolePolicies(rootCtx); err != nil {
		log.Error("iam: seed role policies", slog.Any("err", err))
		return nil, err
	}
	orgRepo := iamdataorg.NewRepo(storage.db)
	orgSvc := iambizorg.New(orgRepo, membershipRepo, authzEnf)
	membershipSvc := iambizmembership.New(membershipRepo, authzEnf)
	const seedName = "默认组织"
	const seedDescription = "首次部署的默认组织，所有现有用户自动加入。可以保留或重命名。"
	// The durable migration marker distinguishes an interrupted installation
	// from one where administrators deliberately removed all memberships.
	if err := orgRepo.SeedLegacyAccounts(rootCtx, seedName, seedDescription); err != nil {
		return nil, fmt.Errorf("iam: seed legacy accounts: %w", err)
	}
	if rows, err := membershipRepo.All(rootCtx); err == nil {
		if err := authzEnf.HydrateMemberships(rootCtx, rows); err != nil {
			log.Warn("iam: hydrate casbin failed", slog.Any("err", err))
		}
	}
	// "默认组织" is the ONLY top-level org by design — every other org
	// must hang under it (enforced in Service.Create after May 2026).
	if seedOrg, err := orgSvc.EnsureSeed(rootCtx, seedName, seedDescription); err != nil {
		log.Warn("iam: seed default org", slog.Any("err", err))
	} else if seedOrg != nil {
		// Reparent any stray top-level org under the seed. Until May
		// 2026 the platform also seeded an "ongridio" vendor org as
		// a sibling of 默认组织; that was confusing UX. Now anything
		// non-seed at top level becomes a child of the seed. Idempotent.
		if allOrgs, err := orgSvc.List(rootCtx); err == nil {
			seedID := seedOrg.ID
			for _, o := range allOrgs {
				if o == nil || o.ID == seedID {
					continue
				}
				if o.ParentID == nil {
					if _, err := orgSvc.Update(rootCtx, o.ID, iambizorg.UpdateInput{
						Name:        o.Name,
						Description: o.Description,
						SetParent:   true,
						ParentID:    &seedID,
					}); err != nil {
						log.Warn("iam: reparent stray top-level org",
							slog.Uint64("org_id", o.ID),
							slog.String("name", o.Name),
							slog.Any("err", err))
					} else {
						log.Info("iam: reparented stray top-level org under default",
							slog.Uint64("org_id", o.ID),
							slog.String("name", o.Name))
					}
				}
			}
		}
	}
	iamSvc.SetOrgs(orgSvc)
	iamSvc.SetMemberships(membershipSvc)
	iamSvc.SetAuthz(authzEnf)
	ssoRepo := iamdatasso.New(storage.db)
	userUC.SetSessionPolicy(ssoRepo)
	signer.SetSessionValidator(ssoRepo)
	iamSvc.SetSSO(iambizsso.New(ssoRepo, authzEnf))

	// Manager-side casbin middleware. Built once, injected into each
	// handler that wants RBAC on its mutating routes. Superuser short-
	// circuit happens inside the middleware so corrupt policies can't
	// lock the system administrator out.
	authzMW := authzmw.New(authzEnf, log.With(slog.String("comp", "authzmw")))

	return &iamModule{authzEnf: authzEnf, userUC: userUC,
		signer:     signer,
		iamHandler: iamHandler,
		authzMW:    authzMW,
		orgSvc:     orgSvc,
	}, nil
}
