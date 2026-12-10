// Package apiserver assembles the conversations aggregated API server: the
// runtime scheme/codecs for the assistant group and the generic apiserver
// wiring that installs the bespoke Conversation REST (a view over the shared
// history store that also archives and deletes) — no etcd, no generic
// registry. It also installs the conversations/sendmessage subresource, the
// execution path: it drives a live agent turn and streams the result back as
// Server-Sent Events (see registry/conversation).
package apiserver

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/klog/v2"

	"github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/apiserver/registry/capabilitygapreport"
	"github.com/milo-os/assistant/internal/apiserver/registry/conversation"
	"github.com/milo-os/assistant/internal/apiserver/registry/endpoint"
	"github.com/milo-os/assistant/internal/gapreport"
	"github.com/milo-os/assistant/internal/history"
	"github.com/milo-os/assistant/internal/ratelimit"
	"github.com/milo-os/assistant/pkg/apis/assistant/install"
	"github.com/milo-os/assistant/pkg/apis/assistant/v1alpha1"
)

// Scheme and Codecs hold the assistant group's internal + versioned types and
// their serializers, shared by the options (legacy codec) and the installed
// API group.
var (
	Scheme = runtime.NewScheme()
	Codecs = serializer.NewCodecFactory(Scheme)
)

func init() {
	install.Install(Scheme)
	metav1.AddToGroupVersion(Scheme, schema.GroupVersion{Version: "v1"})
	unversioned := schema.GroupVersion{Group: "", Version: "v1"}
	Scheme.AddUnversionedTypes(unversioned,
		&metav1.Status{},
		&metav1.APIVersions{},
		&metav1.APIGroupList{},
		&metav1.APIGroup{},
		&metav1.APIResourceList{},
	)
}

// ExtraConfig carries the assistant-group backends into New(): the shared
// conversation store and the read-only view over the shared gap-report store.
type ExtraConfig struct {
	// Conversations backs the conversations resource and its messages
	// subresource. An [history.Editor] rather than a bare Reader because the
	// resource archives (update) and deletes as well as listing.
	Conversations history.Editor
	GapReports    gapreport.Store
	// PublicBaseURL is the address the service advertises to clients
	// (PUBLIC_BASE_URL), served through the assistantendpoints resource so a
	// client can discover where to send A2A traffic. Empty is reported as
	// empty, never guessed.
	PublicBaseURL string
	// Runner drives one agent turn for the conversations/sendmessage
	// subresource — the same [a2a.AgentRunner] seam cmd/assistant's A2A
	// executor drives, built by the same internal/agentwiring constructor, so
	// browser (SSE) and A2A traffic run identical agent wiring. Required for
	// that subresource to be usable; a nil Runner makes Connect fail per-call
	// rather than at startup, since ExtraConfig has no validation hook.
	Runner a2a.AgentRunner

	ChatLimiter *ratelimit.Limiter
}

// Config is the conversations apiserver config: the generic recommended config
// plus our ExtraConfig.
type Config struct {
	GenericConfig *genericapiserver.RecommendedConfig
	ExtraConfig   ExtraConfig
}

// ConversationServer is the assembled apiserver.
type ConversationServer struct {
	GenericAPIServer *genericapiserver.GenericAPIServer
}

type completedConfig struct {
	GenericConfig genericapiserver.CompletedConfig
	ExtraConfig   *ExtraConfig
}

// CompletedConfig is a Config that has been defaulted and is ready to build a
// server; the embedded pointer prevents copying an incomplete config.
type CompletedConfig struct {
	*completedConfig
}

// Complete fills in defaults and returns a config that can build a server.
func (cfg *Config) Complete() CompletedConfig {
	return CompletedConfig{&completedConfig{
		GenericConfig: cfg.GenericConfig.Complete(),
		ExtraConfig:   &cfg.ExtraConfig,
	}}
}

// New builds the generic server and installs the assistant API group with the
// bespoke Conversation storage (get/list/update/delete) and the messages
// subresource.
func (c completedConfig) New() (*ConversationServer, error) {
	genericServer, err := c.GenericConfig.New("assistant-apiserver", genericapiserver.NewEmptyDelegate())
	if err != nil {
		return nil, err
	}

	s := &ConversationServer{GenericAPIServer: genericServer}

	apiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(v1alpha1.GroupName, Scheme, metav1.ParameterCodec, Codecs)

	apiGroupInfo.VersionedResourcesStorageMap["v1alpha1"] = v1alpha1Storage(c.ExtraConfig)

	if err := s.GenericAPIServer.InstallAPIGroup(&apiGroupInfo); err != nil {
		return nil, err
	}

	klog.Info("conversations apiserver initialized")
	return s, nil
}

func v1alpha1Storage(extra *ExtraConfig) map[string]rest.Storage {
	return map[string]rest.Storage{
		"conversations":             conversation.NewConversationREST(extra.Conversations),
		"conversations/messages":    conversation.NewMessagesREST(extra.Conversations),
		"conversations/sendmessage": conversation.NewSendMessageREST(extra.Runner, extra.ChatLimiter),
		"capabilitygapreports":      capabilitygapreport.NewCapabilityGapReportREST(extra.GapReports),
		"capabilitygaps":            capabilitygapreport.NewCapabilityGapREST(extra.GapReports),
		"assistantendpoints":        endpoint.NewAssistantEndpointREST(extra.PublicBaseURL),
	}
}
