package service

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
)

func TestGetFolderPolicyAggregatesOwnersChecksTriggersSecretsAndRunners(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bobby := asUser(t, h, "user_bobby", "bobby")
	carol := asUser(t, h, "user_carol", "carol")
	outsider := asUser(t, h, "user_outsider", "outsider")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "polorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "polorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(bobby, &corev1.RespondToInvitationRequest{Account: "polorg", Accept: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "polorg", Username: "carol", Role: "contributor"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(carol, &corev1.RespondToInvitationRequest{Account: "polorg", Accept: true}); err != nil {
		t.Fatal(err)
	}

	homeRef := &corev1.SliceRef{Account: "polorg", Slice: "home"}

	// Seed nested config first, then root config.yaml (whose required: true
	// check would otherwise gate subsequent commits in the same account).
	commitSliceFile(t, alice, h, mem, homeRef, "/polorg/web/.gitslice/config.yaml", `version: 1
automations:
  build:
    on: [changeset.created, changeset.updated]
    paths: ["src/**"]
    action:
      bash:
        image: node:22
        run: npm run build
  deploy:
    on: [push, manual]
    action:
      http:
        url: https://hooks.example.com/deploy
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/polorg/.gitslice/config.yaml", `version: 1
owners:
  - paths: ["**"]
    owners: ["alice"]
    require: 1
    require_human: 1
automations:
  lint:
    on: [changeset.created, changeset.updated]
    required: true
    action:
      bash:
        image: golang:1.25
        run: go vet ./...
  nightly-loop:
    on: [schedule, manual]
    schedule:
      cron: "0 3 * * *"
    action:
      http:
        url: https://hooks.example.com/nightly
`)

	// Create one account-root secret and one folder-scoped override + folder-only secret.
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "polorg",
		Name:    "SHARED_KEY",
		Value:   "root-val",
		Scope:   &corev1.SecretScope{Paths: []string{"/polorg"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "polorg",
		Name:    "WEB_TOKEN",
		Value:   "web-val",
		Scope:   &corev1.SecretScope{Paths: []string{"/polorg/web"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "polorg",
		Name:    "OTHER_SECRET",
		Value:   "other-val",
		Scope:   &corev1.SecretScope{Paths: []string{"/polorg/api"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Register and attach an account CI runner.
	daemon, err := mem.Agents.RegisterDaemon(context.Background(), storage.AgentDaemonInput{
		SubjectID: "owner_alice",
		Account:   "polorg",
		Name:      "org-ci",
		Runtime:   "ci",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Slice.SetAccountCIDaemon(alice, &corev1.SetAccountCIDaemonRequest{
		Account:  "polorg",
		DaemonId: daemon.Id,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Account admin sees full effective policy at /polorg/web/src.
	got, err := h.Automation.GetFolderPolicy(alice, &corev1.GetFolderPolicyRequest{Path: "/polorg/web/src"})
	if err != nil {
		t.Fatalf("GetFolderPolicy(alice): %v", err)
	}
	if got.Folder != "/polorg/web/src" || got.Account != "polorg" || got.CommitId == "" || got.Ref == "" {
		t.Fatalf("header = %+v", got)
	}
	if got.OwnerConfigPath != "/polorg/.gitslice/config.yaml" || got.OwnerSourceFolder != "/polorg" {
		t.Fatalf("owners source = %q / %q", got.OwnerConfigPath, got.OwnerSourceFolder)
	}
	if len(got.OwnerRules) != 1 || got.OwnerRules[0].Require != 1 || got.OwnerRules[0].RequireHuman != 1 {
		t.Fatalf("owner rules = %+v", got.OwnerRules)
	}
	if len(got.Checks) != 2 || got.Checks[0].Id != "lint" || !got.Checks[0].Required || got.Checks[0].InheritedFrom != "/polorg" ||
		got.Checks[1].Id != "web/build" || got.Checks[1].Required || got.Checks[1].InheritedFrom != "/polorg/web" {
		t.Fatalf("checks = %+v", got.Checks)
	}
	// Child folder policy separates governing inherited checks (with inherited_from)
	// from unrelated parent schedule/manual/push workflows (nightly-loop, web/deploy).
	if len(got.Automations) != 2 || got.Automations[0].Id != "lint" || got.Automations[0].InheritedFrom != "/polorg" ||
		got.Automations[1].Id != "web/build" || got.Automations[1].InheritedFrom != "/polorg/web" {
		t.Fatalf("automations at /polorg/web/src = %+v, want only governing checks [lint, web/build]", got.Automations)
	}
	// Inspecting /polorg/web directly includes its own defined workflow (web/deploy)
	// plus governing checks, still without leaking root nightly-loop.
	gotWeb, err := h.Automation.GetFolderPolicy(alice, &corev1.GetFolderPolicyRequest{Path: "/polorg/web"})
	if err != nil {
		t.Fatalf("GetFolderPolicy(/polorg/web): %v", err)
	}
	if len(gotWeb.Automations) != 3 {
		t.Fatalf("automations at /polorg/web = %+v, want 3 (lint inherited, web/build local, web/deploy local)", gotWeb.Automations)
	}
	for _, a := range gotWeb.Automations {
		if a.Id == "nightly-loop" {
			t.Fatalf("root schedule workflow leaked into /polorg/web policy: %+v", a)
		}
		if a.Id == "web/deploy" && a.InheritedFrom != "" {
			t.Fatalf("local workflow web/deploy should have empty InheritedFrom, got %q", a.InheritedFrom)
		}
	}
	if !got.CanViewSecrets || !got.CanManageSecrets {
		t.Fatalf("expected CanViewSecrets=true and CanManageSecrets=true for admin, got view=%v manage=%v", got.CanViewSecrets, got.CanManageSecrets)
	}
	if len(got.Secrets) != 2 || got.Secrets[0].Name != "SHARED_KEY" || got.Secrets[0].SourceFolder != "/polorg" ||
		got.Secrets[1].Name != "WEB_TOKEN" || got.Secrets[1].SourceFolder != "/polorg/web" {
		t.Fatalf("secrets for admin = %+v", got.Secrets)
	}
	if len(got.CiDaemonIds) != 1 || got.CiDaemonIds[0] != daemon.Id || got.CiDaemonNames[0] != "org-ci" {
		t.Fatalf("ci daemons = %v / %v", got.CiDaemonIds, got.CiDaemonNames)
	}

	// 2. Account writer sees secret names ONLY (no IDs/paths) and CanManageSecrets=false.
	gotWriter, err := h.Automation.GetFolderPolicy(bobby, &corev1.GetFolderPolicyRequest{Path: "/polorg/web/src"})
	if err != nil {
		t.Fatalf("GetFolderPolicy(bobby): %v", err)
	}
	if !gotWriter.CanViewSecrets || gotWriter.CanManageSecrets {
		t.Fatalf("expected CanViewSecrets=true and CanManageSecrets=false for writer, got view=%v manage=%v", gotWriter.CanViewSecrets, gotWriter.CanManageSecrets)
	}
	if len(gotWriter.Secrets) != 2 || gotWriter.Secrets[0].SecretId != "" || gotWriter.Secrets[0].SourceFolder != "" || len(gotWriter.Secrets[0].Paths) != 0 {
		t.Fatalf("writer should see names only, got %+v", gotWriter.Secrets)
	}

	// 2b. Account contributor cannot view secret names (CanViewSecrets=false, Secrets empty).
	gotContrib, err := h.Automation.GetFolderPolicy(carol, &corev1.GetFolderPolicyRequest{Path: "/polorg/web/src"})
	if err != nil {
		t.Fatalf("GetFolderPolicy(carol): %v", err)
	}
	if gotContrib.CanViewSecrets || gotContrib.CanManageSecrets || len(gotContrib.Secrets) != 0 {
		t.Fatalf("contributor should have restricted secrets, got view=%v manage=%v secrets=%+v", gotContrib.CanViewSecrets, gotContrib.CanManageSecrets, gotContrib.Secrets)
	}

	// 3. Unauthorized outsider is denied on private folder.
	_, err = h.Automation.GetFolderPolicy(outsider, &corev1.GetFolderPolicyRequest{Path: "/polorg/web/src"})
	wantCode(t, err, codes.PermissionDenied, "outsider denied private folder policy")
}
