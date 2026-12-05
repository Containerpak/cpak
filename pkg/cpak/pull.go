/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package cpak

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	fvsrepo "github.com/fvs-lab/fvs2/repo"
	"github.com/mirkobrombin/cpak/pkg/integrity"
	"github.com/mirkobrombin/cpak/pkg/logger"
	"github.com/mirkobrombin/cpak/pkg/oci"
	"github.com/mirkobrombin/cpak/pkg/registryauth"
	"github.com/mirkobrombin/cpak/pkg/tools"
	"github.com/schollz/progressbar/v3"
)

// Pull pulls a remote image and unpacks it into the storage folder.
//
// Note: cpak does not offer a standard containers storage, it uses a custom
// storage based on the image layers.
func (c *Cpak) Pull(image string, cpakImageId string) (layers []string, ociConfig string, imageDigest string, err error) {
	return c.pull(image, cpakImageId, "")
}

func (c *Cpak) pull(image string, cpakImageId string, origin string) (layers []string, ociConfig string, imageDigest string, err error) {
	err = tools.ValidateImageName(image)
	if err != nil {
		return
	}

	client := &oci.Client{}
	if origin != "" {
		client.Credentials = registryauth.Provider{Origin: origin, Path: c.Options.RegistryAuthPath}
	}
	img, err := client.Resolve(c.Ctx, image)
	if err != nil {
		return
	}
	imageDigest = img.Digest
	ociConfig = string(img.Config)
	layers, err = c.unpackImageLayers(cpakImageId, client, img.Reference, img.Layers)
	if err != nil {
		return
	}

	return
}

// unpackImageLayers unpacks the image layers into the storage/images folder
// and returns the list of layers.
//
// Note: only the layers that are not already present in the storage are
// downloaded and unpacked.
func (c *Cpak) unpackImageLayers(digest string, client *oci.Client, ref oci.Reference, layerObjs []oci.Descriptor) (layers []string, err error) {
	for _, layer := range layerObjs {
		// Old cache entries could be written without verifying the OCI blob.
		layerID := integrity.VerifiedOCILayerPrefix + strings.TrimPrefix(layer.Digest, "sha256:")
		available, err := c.fvsLayerAvailable(layerID)
		if err != nil {
			return layers, err
		}
		if available {
			bindings, err := c.layerBindings()
			if err != nil {
				return layers, err
			}
			if _, found, err := bindings.Lookup(layerID); err != nil {
				return layers, err
			} else if !found {
				// A pull may have stopped between publishing the verified
				// snapshot and recording its binding.
				if err = c.recordLayerBinding(layerID); err != nil {
					return layers, err
				}
			}
			logger.Printf("Layer %s already present in the store, skipping..", layerID)
		} else if err = c.downloadLayer(client, ref, layer, layerID); err != nil {
			return layers, err
		}

		layers = append(layers, layerID)
	}

	return
}

func (c *Cpak) layerAvailable(digest string) (bool, error) {
	return c.storedLayerAvailable(digest)
}

func (c *Cpak) GetAvailableLayers() (layers []string, err error) {
	seen := make(map[string]bool)
	for _, directory := range []string{c.fvsLayersPath(), c.GetInStoreDir("layers")} {
		files, readErr := os.ReadDir(directory)
		if os.IsNotExist(readErr) {
			continue
		}
		if readErr != nil {
			return nil, readErr
		}
		for _, file := range files {
			if file.IsDir() && !seen[file.Name()] && !strings.Contains(file.Name(), ".partial") {
				seen[file.Name()] = true
				layers = append(layers, filepath.Join(directory, file.Name()))
			}
		}
	}
	return layers, nil
}

// func (c *Cpak) ensureApplicationLayers(layers []string) (err error) {
// 	availableLayers, err := c.GetAvailableLayers()
// 	if err != nil {
// 		return
// 	}

// 	for _, layer := range layers {
// 		found := false
// 		for _, a := range availableLayers {
// 			if strings.Contains(a, layer) {
// 				found = true
// 				break
// 			}
// 		}

// 		if !found {
// 			return fmt.Errorf("layer %s not found", layer)
// 		}
// 	}

// 	return
// }

func (c *Cpak) downloadLayer(client *oci.Client, ref oci.Reference, layer oci.Descriptor, layerID string) (err error) {
	digest := strings.TrimPrefix(layer.Digest, "sha256:")
	layerContent, err := client.ResumableBlob(c.Ctx, ref, layer)
	if err != nil {
		return
	}

	defer layerContent.Close()

	layerSize := layer.Size
	layerHash := digest[:min(12, len(digest))]

	bar := progressbar.NewOptions64(layerSize,
		progressbar.OptionSetTheme(progressbar.Theme{
			Saucer:        "━",
			SaucerHead:    "╸",
			SaucerPadding: " ",
			BarStart:      "",
			BarEnd:        "",
		}),
		// the following add a new line after the progress bar
		progressbar.OptionSetWriter(os.Stderr),
		progressbar.OptionSetDescription("Downloading "+layerHash),
		progressbar.OptionOnCompletion(func() {
			fmt.Fprint(os.Stderr, "\n")
		}),
		progressbar.OptionFullWidth(),
	)
	hash := sha256.New()
	layerInStoreDir, writer, err := c.beginFVSLayerSnapshot(layerID, fvsrepo.SnapshotOptions{
		Message:       "pull " + digest,
		ComputeSHA256: true,
	})
	if err != nil {
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = writer.Abort()
		}
		_ = os.RemoveAll(layerInStoreDir)
	}()

	limited := &io.LimitedReader{R: layerContent, N: layer.Size}
	stream := io.TeeReader(limited, io.MultiWriter(hash, bar))
	extractErr := unpackLayer(c.Ctx, stream, layer.MediaType, writer)
	if extractErr == nil {
		if _, err = io.Copy(io.Discard, stream); err != nil {
			return err
		}
	}
	received := layer.Size - limited.N
	if limited.N != 0 {
		return fmt.Errorf("layer size mismatch for %s: expected %d, received %d", digest, layer.Size, received)
	}
	extra, copyErr := io.Copy(io.Discard, io.LimitReader(layerContent, 1))
	if copyErr != nil {
		return copyErr
	}
	if extra != 0 {
		return fmt.Errorf("layer size mismatch for %s: expected %d, received more than %d", digest, layer.Size, layer.Size)
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != digest {
		return fmt.Errorf("layer digest mismatch for %s", digest)
	}
	if extractErr != nil {
		return extractErr
	}
	if _, err = writer.Commit(); err != nil {
		return err
	}
	committed = true
	if err = publishFVSLayer(layerInStoreDir, c.fvsLayerPath(layerID)); err != nil {
		return
	}
	// The layer has just been proven to be the one the registry named, and the
	// state it produced is on disk. That instant is the only one in which the
	// two can be tied together.
	if err = c.recordLayerBinding(layerID); err != nil {
		return
	}

	return
}
