package db

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestChatGPTPlanCredentialStorageAndRotationCAS(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	defer d.Close()
	ctx := context.Background()
	host1, err := d.ChatGPTPlanHostID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	host2, err := d.ChatGPTPlanHostID(ctx)
	if err != nil || host1 != host2 || !strings.HasPrefix(host1, "urn:uuid:") {
		t.Fatalf("host ID not stable: %q %q %v", host1, host2, err)
	}
	c := &ChatGPTPlanCredential{ClientID: "oaiapp_test_credential", Issuer: "https://auth.example", Subject: "subject-1", Email: "a@example.com", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "access-secret", RefreshToken: "refresh-secret", IDToken: "id-secret", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := d.SaveChatGPTPlanCredential(ctx, c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM chatgpt_plan_credentials WHERE client_id=$1`, c.ClientID) })
	var access, refresh, id string
	if err := d.QueryRow(`SELECT access_token,refresh_token,id_token FROM chatgpt_plan_credentials WHERE id=$1`, c.ID).Scan(&access, &refresh, &id); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{access, refresh, id} {
		if !strings.HasPrefix(v, secretPrefix) || strings.Contains(v, "secret") {
			t.Fatal("credential stored in clear")
		}
	}
	got, err := d.ChatGPTPlanCredential(ctx, c.ID)
	if err != nil || got.AccessToken != c.AccessToken || got.RefreshToken != c.RefreshToken || got.IDToken != c.IDToken {
		t.Fatalf("credential round trip: %+v %v", got, err)
	}
	stale := *got
	got.AccessToken = "access-2"
	got.RefreshToken = "refresh-2"
	ok, err := d.ReplaceChatGPTPlanTokens(ctx, got)
	if err != nil || !ok {
		t.Fatalf("refresh CAS: %v %v", ok, err)
	}
	if ok, err := d.ReplaceChatGPTPlanTokens(ctx, &stale); err != nil || ok {
		t.Fatalf("stale refresh overwrote rotating token: %v %v", ok, err)
	}
	other := *got
	other.Subject = "attacker"
	other.AccessToken = "bad"
	if err := d.SaveChatGPTPlanCredential(ctx, &other); err == nil {
		t.Fatal("registration subject changed")
	}
	if ok, err := d.DeleteChatGPTPlanCredential(ctx, got.ID, stale.Revision); err != nil || ok {
		t.Fatalf("stale delete: %v %v", ok, err)
	}
	accounts, err := d.ListChatGPTPlanAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, account := range accounts {
		if account.ID == got.ID {
			found = true
			if !account.Connected {
				t.Fatal("saved account was not connected")
			}
		}
	}
	if !found {
		t.Fatal("saved account missing from metadata")
	}
	if ok, err := d.ClearChatGPTPlanTokens(ctx, got.ID, got.Revision); err != nil || !ok {
		t.Fatalf("clear: %v %v", ok, err)
	}
	accounts, err = d.ListChatGPTPlanAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts {
		if account.ID == got.ID && account.Connected {
			t.Fatal("cleared account still connected")
		}
	}
	if ok, err := d.DeleteChatGPTPlanCredential(ctx, got.ID, got.Revision+1); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
}
