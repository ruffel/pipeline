package pipeline_test

import "github.com/ruffel/pipeline"

// The tests record values under keys made up as they go, so they name each
// where it is used, and not in a [pipeline.Record] of its own.

func putValue(s pipeline.RecordWriter, key string, v any) error {
	return pipeline.Record[any]{Key: key}.Store(s, v)
}

func putValueOnce(s pipeline.RecordWriter, key string, v any) (bool, error) {
	return pipeline.Record[any]{Key: key}.StoreOnce(s, v)
}

// getValue decodes into v what the step at path, or, for "", the one asking,
// recorded under key.
func getValue[T any](from pipeline.RecordReader, path, key string, v *T) (bool, error) {
	got, found, err := pipeline.Record[T]{Step: path, Key: key}.Load(from)
	if err == nil && found {
		*v = got
	}

	return found, err
}

// orderAt is the order that the step at path records under key.
func orderAt(path, key string) pipeline.Record[[]string] {
	return pipeline.Record[[]string]{Step: path, Key: key}
}

// liveInputs is what the run was given with WithInputs, whatever its type.
func liveInputs(from pipeline.InputsReader) any {
	in, _ := pipeline.InputsOf[any](from)

	return in
}
