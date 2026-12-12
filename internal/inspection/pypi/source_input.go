package pypi

import (
	"context"
	"errors"
	"os"
	"strings"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
)

// ReadPythonSourceInput reads the exact source members of a previously measured
// archive from its private Run intake for the source scanner.
func (i *StaticInspector) ReadPythonSourceInput(ctx context.Context, artifact domain.AcquiredArtifact, expected artifactpypi.PythonSourceInventory, maxBytes int64) ([]artifactpypi.PythonSourceFile, error) {
	return i.readPythonContent(ctx, artifact, expected, maxBytes, nil)
}

func (i *StaticInspector) readPythonContent(ctx context.Context, artifact domain.AcquiredArtifact, expected artifactpypi.PythonSourceInventory, maxBytes int64, inspect artifactpypi.ExtensionInspector) ([]artifactpypi.PythonSourceFile, error) {
	if i == nil || ctx == nil || artifact.SizeBytes() == 0 {
		return nil, errors.New("python source input requires a controlled acquisition")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limits := artifactpypi.ResourcePolicyFromContext(ctx).WheelLimits()
	archiveLimit := limits.MaxCompressed
	variant := artifact.Identity().Variant()
	if variant == "sdist" {
		archiveLimit = artifactpypi.DefaultSdistLimits().MaxCompressed
	}
	var files []artifactpypi.PythonSourceFile
	err := i.withMeasuredIntakeRun(artifact, func(run *os.Root, filenameRecord, archiveName string) error {
		filenameBytes, err := readConsoleIntakeSnapshot(ctx, run, filenameRecord, 512, 0)
		if err != nil {
			return err
		}
		filename := string(filenameBytes)
		nameVariant, ok := pypiVariant(filename)
		if !ok || (nameVariant != variant && !(nameVariant == "wheel" && variant == "derived-wheel")) || strings.ContainsAny(filename, `/\`) {
			return errors.New("python source input filename does not match the acquired artifact")
		}
		return withMeasuredIntakeFile(run, archiveName, archiveLimit, artifact.SizeBytes(), func(file *os.File, _ int64) error {
			var err error
			files, err = artifactpypi.ReadPythonContent(ctx, file, artifact, filename, i.target, limits, expected, maxBytes, inspect)
			return err
		})
	})
	if err := errors.Join(err, ctx.Err(), context.Cause(ctx)); err != nil {
		return nil, err
	}
	return files, nil
}
