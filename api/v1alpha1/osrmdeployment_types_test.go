package v1alpha1

import (
	"testing"

	"k8s.io/utils/ptr"
)

const matchingSizeName = "max-matching-size"

// The controller's copy of the OSRMDeployment is the base of its status patch,
// so a copy of spec.serving.args must share no pointer or slice with the original:
// editing the copy's thread count or extra flags leaves the original as it was.
func TestServingArgsDeepCopyIsIndependent(t *testing.T) {
	original := &OSRMDeployment{Spec: OSRMDeploymentSpec{Serving: ServingSpec{Args: ServingArgsSpec{
		Threads:      ptr.To[int32](6),
		MaxTableSize: ptr.To[int32](8000),
		Extra:        []ServingExtraArg{{Name: matchingSizeName, Value: "1000"}},
	}}}}

	copied := original.DeepCopy()
	*copied.Spec.Serving.Args.Threads = 12
	*copied.Spec.Serving.Args.MaxTableSize = 9000
	copied.Spec.Serving.Args.Extra[0].Value = "2000"

	args := original.Spec.Serving.Args
	if *args.Threads != 6 {
		t.Errorf("original threads = %d after editing the copy, want 6", *args.Threads)
	}
	if *args.MaxTableSize != 8000 {
		t.Errorf("original maxTableSize = %d after editing the copy, want 8000", *args.MaxTableSize)
	}
	if args.Extra[0].Value != "1000" {
		t.Errorf("original extra value = %q after editing the copy, want 1000", args.Extra[0].Value)
	}
}

func TestServingArgsSpecDeepCopyIsIndependent(t *testing.T) {
	original := &ServingArgsSpec{
		Threads:      ptr.To[int32](6),
		MaxTableSize: ptr.To[int32](8000),
		Extra:        []ServingExtraArg{{Name: matchingSizeName, Value: "1000"}},
	}

	copied := original.DeepCopy()
	*copied.Threads = 12
	*copied.MaxTableSize = 9000
	copied.Extra[0].Value = "2000"

	if *original.Threads != 6 {
		t.Errorf("original threads = %d after editing the copy, want 6", *original.Threads)
	}
	if *original.MaxTableSize != 8000 {
		t.Errorf("original maxTableSize = %d after editing the copy, want 8000", *original.MaxTableSize)
	}
	if original.Extra[0].Value != "1000" {
		t.Errorf("original extra value = %q after editing the copy, want 1000", original.Extra[0].Value)
	}
}

func TestServingArgsDeepCopyOfNil(t *testing.T) {
	var args *ServingArgsSpec
	if args.DeepCopy() != nil {
		t.Error("DeepCopy of a nil ServingArgsSpec is not nil")
	}
	var extra *ServingExtraArg
	if extra.DeepCopy() != nil {
		t.Error("DeepCopy of a nil ServingExtraArg is not nil")
	}
}

func TestServingExtraArgDeepCopy(t *testing.T) {
	original := &ServingExtraArg{Name: matchingSizeName, Value: "1000"}
	copied := original.DeepCopy()
	copied.Value = "2000"
	if original.Value != "1000" {
		t.Errorf("original value = %q after editing the copy, want 1000", original.Value)
	}
}
