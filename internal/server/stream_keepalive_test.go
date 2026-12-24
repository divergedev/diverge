package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	"github.com/divergedev/diverge/api/gen/diverge/v1alpha1/divergev1alpha1connect"
	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/server/auth"
	"github.com/divergedev/diverge/internal/server/streaming"
)

func TestDefaultStreamKeepaliveAndHelper(t *testing.T) {
	assert.Equal(t, 25*time.Second, DefaultStreamKeepaliveInterval)

	for _, d := range []time.Duration{0, -time.Second} {
		ch, stop := newKeepaliveTicker(d)
		assert.Nil(t, ch)
		require.NotNil(t, stop)
		stop()
	}

	ch, stop := newKeepaliveTicker(10 * time.Millisecond)
	require.NotNil(t, ch)
	defer stop()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("expected ticker channel to fire")
	}
}

// newIdleLogK8sServer starts a mock Kubernetes API server that allows all
// SubjectAccessReviews and holds pod log streams open (idle) until the
// request context is cancelled.
func newIdleLogK8sServer(t *testing.T) (kubernetes.Interface, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var openStreams atomic.Int64
	var openedStreams atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/subjectaccessreviews") {
			var sar authorizationv1.SubjectAccessReview
			if err := json.NewDecoder(r.Body).Decode(&sar); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sar.Status.Allowed = true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&sar)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/log") {
			openedStreams.Add(1)
			openStreams.Add(1)
			defer openStreams.Add(-1)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	cs, err := kubernetes.NewForConfig(&rest.Config{
		Host: srv.URL,
		ContentConfig: rest.ContentConfig{
			ContentType: runtime.ContentTypeJSON,
		},
	})
	require.NoError(t, err)
	return cs, &openStreams, &openedStreams
}

type keepaliveTestFixture struct {
	mux           *http.ServeMux
	srv           *httptest.Server
	handlerDone   chan struct{}
	openStreams   *atomic.Int64
	openedStreams *atomic.Int64
	informerMgr   *streaming.InformerManager
}

func newKeepaliveTestFixture(t *testing.T, interval time.Duration) *keepaliveTestFixture {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	envPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-env-pod",
			Namespace: "default",
			Labels: map[string]string{
				"divergedev.com/environment": "demo-env",
			},
		},
	}
	envObj := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-env",
			Namespace: "default",
		},
	}
	taskObj := &v1alpha1.AgentTask{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-task",
			Namespace: "default",
		},
		Status: v1alpha1.AgentTaskStatus{
			SandboxPodName: "demo-task-pod",
		},
	}

	crClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(envObj, envPod, taskObj).Build()
	k8sClient, openStreams, openedStreams := newIdleLogK8sServer(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	informerMgr := streaming.NewInformerManager(logger, streaming.BroadcasterMetrics{})
	t.Cleanup(informerMgr.Close)

	mux, _ := NewServeMux(ServeMuxConfig{
		Client:                  crClient,
		K8sClient:               k8sClient,
		InformerMgr:             informerMgr,
		LogStreamer:             streaming.NewLogStreamer(k8sClient),
		StreamLimiter:           NewStreamLimiter(50, 20),
		Logger:                  logger,
		AuditLogger:             NewAuditLogger(logger),
		StreamKeepaliveInterval: interval,
	})

	handlerDone := make(chan struct{}, 1)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			select {
			case handlerDone <- struct{}{}:
			default:
			}
		}()
		ctx := auth.ContextWithUserInfo(r.Context(), &auth.UserInfo{Username: "test-user"})
		mux.ServeHTTP(w, r.WithContext(ctx))
	})

	srv := httptest.NewServer(wrapped)
	t.Cleanup(srv.Close)

	return &keepaliveTestFixture{
		mux:           mux,
		srv:           srv,
		handlerDone:   handlerDone,
		openStreams:   openStreams,
		openedStreams: openedStreams,
		informerMgr:   informerMgr,
	}
}

func waitHandlerExit(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for streaming handler to exit after context cancellation")
	}
}

func waitStreamsDrained(t *testing.T, openStreams *atomic.Int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		return openStreams.Load() == 0
	}, 2*time.Second, 10*time.Millisecond, "expected upstream pod log streams to close cleanly")
}

func TestStreamKeepalive_WatchEnvironments(t *testing.T) {
	t.Run("sends empty keepalive frame when idle", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 25*time.Millisecond)
		client := divergev1alpha1connect.NewEnvironmentServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		stream, err := client.WatchEnvironments(ctx, connect.NewRequest(&pb.WatchEnvironmentsRequest{Namespace: "default"}))
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()

		var gotKeepalive bool
		for stream.Receive() {
			msg := stream.Msg()
			if msg.GetType() == pb.WatchEventType_WATCH_EVENT_TYPE_UNSPECIFIED &&
				msg.GetEnvironment() == nil &&
				msg.GetResourceVersion() == "" {
				gotKeepalive = true
				cancel()
				break
			}
		}
		assert.True(t, gotKeepalive, "expected at least one empty keepalive frame, err=%v", stream.Err())
		waitHandlerExit(t, f.handlerDone)
	})

	t.Run("disabled when interval is zero", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 0)
		client := divergev1alpha1connect.NewEnvironmentServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelTimer := time.AfterFunc(120*time.Millisecond, cancel)
		defer cancelTimer.Stop()

		stream, err := client.WatchEnvironments(ctx, connect.NewRequest(&pb.WatchEnvironmentsRequest{Namespace: "default"}))
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()

		keepalives := 0
		for stream.Receive() {
			msg := stream.Msg()
			if msg.GetType() == pb.WatchEventType_WATCH_EVENT_TYPE_UNSPECIFIED &&
				msg.GetEnvironment() == nil &&
				msg.GetResourceVersion() == "" {
				keepalives++
			}
		}
		assert.Zero(t, keepalives, "expected no keepalive frames when interval is 0, err=%v", stream.Err())
		require.ErrorIs(t, ctx.Err(), context.Canceled, "stream ended before client cancel; err=%v", stream.Err())
		if err := stream.Err(); err != nil {
			assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "expected canceled (not RPC error): %v", err)
		}
		waitHandlerExit(t, f.handlerDone)
	})
}

func TestStreamKeepalive_WatchPreviewGroups(t *testing.T) {
	t.Run("sends empty keepalive frame when idle", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 25*time.Millisecond)
		client := divergev1alpha1connect.NewPreviewGroupServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		stream, err := client.WatchPreviewGroups(ctx, connect.NewRequest(&pb.WatchPreviewGroupsRequest{Namespace: "default"}))
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()

		var gotKeepalive bool
		for stream.Receive() {
			msg := stream.Msg()
			if msg.GetType() == pb.WatchEventType_WATCH_EVENT_TYPE_UNSPECIFIED &&
				msg.GetPreviewGroup() == nil &&
				msg.GetResourceVersion() == "" {
				gotKeepalive = true
				cancel()
				break
			}
		}
		assert.True(t, gotKeepalive, "expected at least one empty keepalive frame, err=%v", stream.Err())
		waitHandlerExit(t, f.handlerDone)
	})

	t.Run("disabled when interval is zero", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 0)
		client := divergev1alpha1connect.NewPreviewGroupServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelTimer := time.AfterFunc(120*time.Millisecond, cancel)
		defer cancelTimer.Stop()

		stream, err := client.WatchPreviewGroups(ctx, connect.NewRequest(&pb.WatchPreviewGroupsRequest{Namespace: "default"}))
		if err != nil {
			// With zero initial events and no keepalive frames, HTTP response headers are never flushed before cancel.
			require.ErrorIs(t, ctx.Err(), context.Canceled, "stream failed before client cancel; err=%v", err)
			assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "expected canceled (not RPC error): %v", err)
			waitHandlerExit(t, f.handlerDone)
			return
		}
		defer func() { _ = stream.Close() }()

		keepalives := 0
		for stream.Receive() {
			msg := stream.Msg()
			if msg.GetType() == pb.WatchEventType_WATCH_EVENT_TYPE_UNSPECIFIED &&
				msg.GetPreviewGroup() == nil &&
				msg.GetResourceVersion() == "" {
				keepalives++
			}
		}
		assert.Zero(t, keepalives, "expected no keepalive frames when interval is 0, err=%v", stream.Err())
		require.ErrorIs(t, ctx.Err(), context.Canceled, "stream ended before client cancel; err=%v", stream.Err())
		if err := stream.Err(); err != nil {
			assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "expected canceled (not RPC error): %v", err)
		}
		waitHandlerExit(t, f.handlerDone)
	})
}

func TestStreamKeepalive_StreamLogs(t *testing.T) {
	t.Run("sends empty keepalive frame when idle", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 25*time.Millisecond)
		client := divergev1alpha1connect.NewEnvironmentServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		stream, err := client.StreamLogs(ctx, connect.NewRequest(&pb.StreamLogsRequest{
			Namespace:       "default",
			EnvironmentName: "demo-env",
			Follow:          true,
		}))
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()

		var gotKeepalive bool
		for stream.Receive() {
			msg := stream.Msg()
			if msg.GetPodName() == "" &&
				msg.GetContainerName() == "" &&
				msg.GetServiceName() == "" &&
				msg.GetContent() == "" &&
				msg.GetTimestamp() == nil {
				gotKeepalive = true
				require.Eventually(t, func() bool {
					return f.openedStreams.Load() >= 1
				}, 2*time.Second, 10*time.Millisecond, "expected upstream pod log stream to open")
				cancel()
				break
			}
		}
		assert.True(t, gotKeepalive, "expected at least one empty keepalive frame, err=%v", stream.Err())
		waitHandlerExit(t, f.handlerDone)
		waitStreamsDrained(t, f.openStreams)
	})

	t.Run("disabled when interval is zero", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 0)
		client := divergev1alpha1connect.NewEnvironmentServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelTimer := time.AfterFunc(120*time.Millisecond, cancel)
		defer cancelTimer.Stop()

		stream, err := client.StreamLogs(ctx, connect.NewRequest(&pb.StreamLogsRequest{
			Namespace:       "default",
			EnvironmentName: "demo-env",
			Follow:          true,
		}))
		if err != nil {
			require.ErrorIs(t, ctx.Err(), context.Canceled, "stream failed before client cancel; err=%v", err)
			assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "expected canceled (not RPC error): %v", err)
			waitHandlerExit(t, f.handlerDone)
			waitStreamsDrained(t, f.openStreams)
			assert.GreaterOrEqual(t, f.openedStreams.Load(), int64(1), "expected upstream pod log stream to have opened")
			return
		}
		defer func() { _ = stream.Close() }()

		frames := 0
		for stream.Receive() {
			frames++
		}
		assert.Zero(t, frames, "expected no keepalive frames when interval is 0, err=%v", stream.Err())
		require.ErrorIs(t, ctx.Err(), context.Canceled, "stream ended before client cancel; err=%v", stream.Err())
		if err := stream.Err(); err != nil {
			assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "expected canceled (not RPC error): %v", err)
		}
		waitHandlerExit(t, f.handlerDone)
		waitStreamsDrained(t, f.openStreams)
		assert.GreaterOrEqual(t, f.openedStreams.Load(), int64(1), "expected upstream pod log stream to have opened")
	})
}

func TestStreamKeepalive_StreamTaskLogs(t *testing.T) {
	t.Run("sends empty keepalive frame when idle", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 25*time.Millisecond)
		client := divergev1alpha1connect.NewAgentTaskServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		stream, err := client.StreamTaskLogs(ctx, connect.NewRequest(&pb.StreamTaskLogsRequest{
			Namespace: "default",
			Name:      "demo-task",
			Follow:    true,
		}))
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()

		var gotKeepalive bool
		for stream.Receive() {
			msg := stream.Msg()
			if len(msg.GetChunk()) == 0 && msg.GetTimestamp() == nil {
				gotKeepalive = true
				require.Eventually(t, func() bool {
					return f.openedStreams.Load() >= 1
				}, 2*time.Second, 10*time.Millisecond, "expected upstream pod log stream to open")
				cancel()
				break
			}
		}
		assert.True(t, gotKeepalive, "expected at least one empty keepalive frame, err=%v", stream.Err())
		waitHandlerExit(t, f.handlerDone)
		waitStreamsDrained(t, f.openStreams)
	})

	t.Run("disabled when interval is zero", func(t *testing.T) {
		f := newKeepaliveTestFixture(t, 0)
		client := divergev1alpha1connect.NewAgentTaskServiceClient(f.srv.Client(), f.srv.URL)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelTimer := time.AfterFunc(120*time.Millisecond, cancel)
		defer cancelTimer.Stop()

		stream, err := client.StreamTaskLogs(ctx, connect.NewRequest(&pb.StreamTaskLogsRequest{
			Namespace: "default",
			Name:      "demo-task",
			Follow:    true,
		}))
		if err != nil {
			require.ErrorIs(t, ctx.Err(), context.Canceled, "stream failed before client cancel; err=%v", err)
			assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "expected canceled (not RPC error): %v", err)
			waitHandlerExit(t, f.handlerDone)
			waitStreamsDrained(t, f.openStreams)
			assert.GreaterOrEqual(t, f.openedStreams.Load(), int64(1), "expected upstream pod log stream to have opened")
			return
		}
		defer func() { _ = stream.Close() }()

		frames := 0
		for stream.Receive() {
			frames++
		}
		assert.Zero(t, frames, "expected no keepalive frames when interval is 0, err=%v", stream.Err())
		require.ErrorIs(t, ctx.Err(), context.Canceled, "stream ended before client cancel; err=%v", stream.Err())
		if err := stream.Err(); err != nil {
			assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "expected canceled (not RPC error): %v", err)
		}
		waitHandlerExit(t, f.handlerDone)
		waitStreamsDrained(t, f.openStreams)
		assert.GreaterOrEqual(t, f.openedStreams.Load(), int64(1), "expected upstream pod log stream to have opened")
	})
}
