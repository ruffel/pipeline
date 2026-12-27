package pipelinetest_test

import "github.com/ruffel/pipeline"

// The tests record values under keys made up as they go, so they name each
// where it is used, and not in a [pipeline.Record] of its own.

func putValue(s pipeline.RecordWriter, key string, v any) error {
	return pipeline.Record[any]{Key: key}.Store(s, v)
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

// passItem records that the target with this id passed.
func passItem(sc *pipeline.StepContext, id, msg string) error {
	items := sc.NewItems()
	items.Add(id, nil, msg)

	return items.Err()
}
