package snapshot

import (
	"context"
	"errors"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func snapshotClass(name string, isDefault bool) *snapshotv1.VolumeSnapshotClass {
	vsc := &snapshotv1.VolumeSnapshotClass{
		ObjectMeta:     metav1.ObjectMeta{Name: name},
		Driver:         "test.csi.example.com",
		DeletionPolicy: snapshotv1.VolumeSnapshotContentDelete,
	}
	if isDefault {
		vsc.Annotations = map[string]string{DefaultSnapshotClassAnnotation: "true"}
	}
	return vsc
}

// noMatchInterceptor simulates a cluster without the snapshot.storage.k8s.io API group.
func noMatchInterceptor() interceptor.Funcs {
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{
		Group: "snapshot.storage.k8s.io", Kind: "VolumeSnapshotClass",
	}}
	return interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*snapshotv1.VolumeSnapshotClass); ok {
				return noMatch
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList,
			opts ...client.ListOption) error {
			if _, ok := list.(*snapshotv1.VolumeSnapshotClassList); ok {
				return noMatch
			}
			return cl.List(ctx, list, opts...)
		},
	}
}

func TestCheckSnapshotPrereqsNamedClass(t *testing.T) {
	ctx := context.Background()
	spec := newDataset().Spec.Storage
	spec.SnapshotClassName = ptr.To("named-class")

	t.Run("present", func(t *testing.T) {
		h := setup(t, snapshotClass("named-class", false))
		if err := h.CheckSnapshotPrereqs(ctx, spec); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("missing", func(t *testing.T) {
		// A default class exists, but the explicitly named one does not — the
		// named class wins.
		h := setup(t, snapshotClass("other", true))
		if err := h.CheckSnapshotPrereqs(ctx, spec); !errors.Is(err, ErrSnapshotClassNotFound) {
			t.Errorf("err = %v, want ErrSnapshotClassNotFound", err)
		}
	})

	t.Run("API missing", func(t *testing.T) {
		h := setupWithInterceptor(t, noMatchInterceptor())
		if err := h.CheckSnapshotPrereqs(ctx, spec); !errors.Is(err, ErrSnapshotAPIMissing) {
			t.Errorf("err = %v, want ErrSnapshotAPIMissing", err)
		}
	})

	t.Run("wraps transient error", func(t *testing.T) {
		h := setupWithInterceptor(t, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*snapshotv1.VolumeSnapshotClass); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		err := h.CheckSnapshotPrereqs(ctx, spec)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})
}

// "Does the named class resolve?" has one implementation, so the two steps that ask it
// report the same sentinel for the same cluster. They drifted before: the pass mapped a
// missing snapshot API to a generic error while the prereq check mapped it to
// ErrSnapshotAPIMissing, so a fix to one left the other on the old behaviour.
func TestNamedClassResolvesTheSameWayInBothSteps(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	ds.Spec.Storage.SnapshotClassName = ptr.To("named-class")

	for _, tt := range []struct {
		name    string
		handler func(*testing.T) *SnapshotHandler
		want    error
	}{
		{"class present", func(t *testing.T) *SnapshotHandler {
			return setup(t, ds, snapshotClass("named-class", false))
		}, nil},
		{"class missing", func(t *testing.T) *SnapshotHandler {
			// A default class exists, but the named one does not.
			return setup(t, ds, snapshotClass("other", true))
		}, ErrSnapshotClassNotFound},
		{"snapshot API missing", func(t *testing.T) *SnapshotHandler {
			return setupWithInterceptor(t, noMatchInterceptor(), ds)
		}, ErrSnapshotAPIMissing},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A handler each, because the pass writes and the prereq check must see
			// the cluster as it was.
			_, passErr := tt.handler(t).Reconcile(ctx, ds)
			prereqErr := tt.handler(t).CheckSnapshotPrereqs(ctx, ds.Spec.Storage)

			if tt.want == nil {
				// The pass goes on to create the snapshot, so all that is asserted
				// here is that the class check did not stop it.
				for _, sentinel := range []error{ErrSnapshotClassNotFound, ErrSnapshotAPIMissing} {
					if errors.Is(passErr, sentinel) {
						t.Errorf("pass err = %v, want the named class to resolve", passErr)
					}
				}
				if prereqErr != nil {
					t.Errorf("prereq err = %v, want nil", prereqErr)
				}
				return
			}
			if !errors.Is(passErr, tt.want) {
				t.Errorf("pass err = %v, want %v", passErr, tt.want)
			}
			if !errors.Is(prereqErr, tt.want) {
				t.Errorf("prereq err = %v, want %v", prereqErr, tt.want)
			}
		})
	}
}

func TestCheckSnapshotPrereqsDefaultClass(t *testing.T) {
	ctx := context.Background()
	spec := newDataset().Spec.Storage // SnapshotClassName unset → default resolution

	t.Run("default annotated class present", func(t *testing.T) {
		h := setup(t, snapshotClass("some-default", true))
		if err := h.CheckSnapshotPrereqs(ctx, spec); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("classes exist but none default", func(t *testing.T) {
		h := setup(t, snapshotClass("not-default", false))
		if err := h.CheckSnapshotPrereqs(ctx, spec); !errors.Is(err, ErrSnapshotClassNotFound) {
			t.Errorf("err = %v, want ErrSnapshotClassNotFound", err)
		}
	})

	t.Run("no classes at all", func(t *testing.T) {
		h := setup(t)
		if err := h.CheckSnapshotPrereqs(ctx, spec); !errors.Is(err, ErrSnapshotClassNotFound) {
			t.Errorf("err = %v, want ErrSnapshotClassNotFound", err)
		}
	})

	t.Run("API missing", func(t *testing.T) {
		h := setupWithInterceptor(t, noMatchInterceptor())
		if err := h.CheckSnapshotPrereqs(ctx, spec); !errors.Is(err, ErrSnapshotAPIMissing) {
			t.Errorf("err = %v, want ErrSnapshotAPIMissing", err)
		}
	})
}
