package remote

import (
	"reflect"

	"google.golang.org/protobuf/proto"

	"github.com/zestor-dev/zestor/codec"
)

// unmarshalAs decodes data into dest. Callers pass &v where v has the value
// type. When that type is already a pointer, dest is a pointer to a nil
// pointer: the codec allocates a value for a non-null payload and leaves
// dest nil for JSON or YAML null.
func unmarshalAs[T any](c codec.Codec, data []byte, dest *T) error {
	return c.Unmarshal(data, dest)
}

func sameValue[T any](a, b T) bool {
	if am, ok := any(a).(proto.Message); ok {
		bm, ok := any(b).(proto.Message)
		return ok && proto.Equal(am, bm)
	}
	return reflect.DeepEqual(a, b)
}
