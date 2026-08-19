package storage

import (
	"context"
	"errors"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func storageClass(mode *storagev1.VolumeBindingMode) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: testStorageClass},
		Provisioner:       "test.csi.example.com",
		VolumeBindingMode: mode,
	}
}

func TestCheckBuildStorageClass(t *testing.T) {
	ctx := context.Background()
	immediate := storagev1.VolumeBindingImmediate

	t.Run("exists with any binding mode", func(t *testing.T) {
		// The build PVC provisions fine on Immediate — WFFC is a serving-mode
		// requirement only.
		h := setup(t, storageClass(&immediate))
		if err := h.CheckBuildStorageClass(ctx, testStorageClass); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("missing", func(t *testing.T) {
		h := setup(t)
		if err := h.CheckBuildStorageClass(ctx, testStorageClass); !errors.Is(err, ErrStorageClassNotFound) {
			t.Errorf("err = %v, want ErrStorageClassNotFound", err)
		}
	})

	t.Run("wraps transient error", func(t *testing.T) {
		h := setupWithInterceptor(t, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*storagev1.StorageClass); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		err := h.CheckBuildStorageClass(ctx, testStorageClass)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})
}

func TestCheckServingStorageClass(t *testing.T) {
	ctx := context.Background()
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	immediate := storagev1.VolumeBindingImmediate

	t.Run("WFFC passes", func(t *testing.T) {
		h := setup(t, storageClass(&wffc))
		if err := h.CheckServingStorageClass(ctx, testStorageClass); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("missing", func(t *testing.T) {
		h := setup(t)
		if err := h.CheckServingStorageClass(ctx, testStorageClass); !errors.Is(err, ErrStorageClassNotFound) {
			t.Errorf("err = %v, want ErrStorageClassNotFound", err)
		}
	})

	t.Run("Immediate binding rejected", func(t *testing.T) {
		h := setup(t, storageClass(&immediate))
		if err := h.CheckServingStorageClass(ctx, testStorageClass); !errors.Is(err, ErrStorageClassNotWFFC) {
			t.Errorf("err = %v, want ErrStorageClassNotWFFC", err)
		}
	})

	t.Run("nil binding mode rejected", func(t *testing.T) {
		h := setup(t, storageClass(nil))
		if err := h.CheckServingStorageClass(ctx, testStorageClass); !errors.Is(err, ErrStorageClassNotWFFC) {
			t.Errorf("err = %v, want ErrStorageClassNotWFFC", err)
		}
	})
}
