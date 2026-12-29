package runseat

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func grantServe(model runcontrol.ServedModel) Serve {
	digest := strings.Repeat("a", 64)
	return Serve{Slot: "serve", Model: model, PredictSHA256: digest, HubAccess: runcontrol.ServeHubAccessGrant,
		Ticket:     runcontrol.ServeTicket{TicketID: "stk_1", SHA256: digest, ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)},
		HubOrigins: []string{"https://hub.example.com"}}
}

func hubModel(repo string) runcontrol.ServedModel {
	return runcontrol.ServedModel{Source: "beam-hub", Endpoint: "https://hub.example.com", Repo: repo, Revision: strings.Repeat("c", 40),
		Format: "transformers", Files: []runcontrol.ServedModelFile{{Path: "model.safetensors", SizeBytes: 8, SHA256: strings.Repeat("d", 64)}}}
}

func TestGrantedServeIsAWholeBeamHubModel(t *testing.T) {
	slots := []SlotAction{{Slot: "serve"}}
	adapter := hubModel("acme/support-lora")
	base := hubModel("qwen/qwen2.5-0.5b-instruct")
	adapter.Base = &base
	huggingFaceAdapter := runcontrol.ServedModel{Source: "huggingface", Repo: "org/lora", Revision: strings.Repeat("e", 40), Format: "transformers",
		Files: []runcontrol.ServedModelFile{{Path: "adapter.safetensors", SizeBytes: 8}}, Base: &base}
	for name, serve := range map[string]Serve{"a Hub model": grantServe(hubModel("acme/classifier")), "a Hub adapter on a Hub base": grantServe(adapter),
		"a Hugging Face adapter on a Hub base": grantServe(huggingFaceAdapter)} {
		if err := serve.Validate(slots); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	huggingFace := grantServe(runcontrol.ServedModel{Source: "huggingface", Repo: "org/model", Revision: strings.Repeat("e", 40), Format: "transformers",
		Files: []runcontrol.ServedModelFile{{Path: "model.safetensors", SizeBytes: 8}}})
	sharded := grantServe(hubModel("acme/classifier"))
	sharded.Shard = &runcontrol.OfferShard{Shard: 0, Range: [2]int64{0, 4}}
	head := grantServe(hubModel("acme/classifier"))
	head.Head = true
	unknown := grantServe(hubModel("acme/classifier"))
	unknown.HubAccess = "token"
	for name, serve := range map[string]Serve{"no Hub file": huggingFace, "a shard": sharded, "a head": head, "another hub_access": unknown} {
		if err := serve.Validate(slots); err == nil || !strings.HasPrefix(err.Error(), "serve_invalid") {
			t.Fatalf("%s: %v, want serve_invalid", name, err)
		}
	}
}

func TestPrivateModelName(t *testing.T) {
	model := hubModel("Acme/Support-Classifier")
	model.Endpoint = "https://Hub.Example.com/"
	digest := sha256.Sum256([]byte("beam-hub\nhttps://hub.example.com\nAcme/Support-Classifier"))
	want := "a private model (" + hex.EncodeToString(digest[:])[:8] + ")"
	granted := grantServe(model)
	if name := granted.ModelName(); name != want || strings.Contains(name, "Acme") || strings.Contains(name, model.Revision) {
		t.Fatalf("granted seat's model named %q, want %q", name, want)
	}
	base := hubModel("acme/base")
	onHubBase := runcontrol.ServedModel{Source: "huggingface", Repo: "org/lora", Revision: strings.Repeat("e", 40), Base: &base}
	if PrivateModelName(onHubBase) != PrivateModelName(base) {
		t.Fatal("a Hugging Face adapter on a Hub base is not named by its base's scope")
	}
	public := granted
	public.HubAccess = ""
	if name := public.ModelName(); name != model.Repo+"@"+model.Revision {
		t.Fatalf("public seat's model named %q", name)
	}
}
