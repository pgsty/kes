// Copyright 2022 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"time"

	"aead.dev/mtls"
	server "github.com/minio/kes"
	"github.com/minio/kes/internal/cli"
	"github.com/minio/kes/internal/crypto"
	"github.com/minio/kes/kesconf"
	"github.com/minio/kms-go/kes"
	"github.com/minio/kms-go/kms"
	flag "github.com/spf13/pflag"
)

const migrateUsage = `Usage:
    kes migrate [-f] [--merge] [--from FILE] [--to FILE] [PATTERN]
    kes migrate [-k] [-f] [--merge] [--from FILE] [--s HOST] [-e ENCLAVE]
                [-a KEY] [PATTERN]

Options:
    --from <PATH>            Path to source KES config file.
    --to   <PATH>            Path to target KES config file.

    -s, --server HOST        KMS server endpoint to which keys are migrated.
                             Defaults to the value of $MINIO_KMS_SERVER
    -e, --enclave ENCLAVE    KMS enclave endpoint to which keys are migrated.
                             Defaults to the value of $MINIO_KMS_ENCLAVE
    -a, --api-key KEY        KMS API key used to authenticate to the KMS server.
                             Defaults to the value of $MINIO_KMS_API_KEY
    -k, --insecure           Skip KMS server certificate verification.

    -f, --force              Replace conflicting keys only on filesystem targets.
                             Other backends and KMS never delete existing keys.
                             KMS imports the encryption key only, without HMAC.

    --merge                  Merge the source into the target by only migrating
                             those keys that do not exist at the target.
`

func migrate(args []string) {
	var (
		insecureSkipVerify bool
		force              bool
		merge              bool
		fromPath           string
		toPath             string
		kmsServer          string
		kmsEnclave         string
		kmsAPIKey          string
	)

	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, migrateUsage) }

	flags.BoolVarP(&insecureSkipVerify, "insecure", "k", false, "")
	flags.BoolVarP(&force, "force", "f", false, "")
	flags.BoolVar(&merge, "merge", false, "")
	flags.StringVar(&fromPath, "from", "", "")
	flags.StringVar(&toPath, "to", "", "")
	flags.StringVarP(&kmsServer, "server", "s", cli.Env("MINIO_KMS_SERVER"), "")
	flags.StringVarP(&kmsEnclave, "enclave", "e", cli.Env("MINIO_KMS_ENCLAVE"), "")
	flags.StringVarP(&kmsAPIKey, "api-key", "a", cli.Env("MINIO_KMS_API_KEY"), "")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		cli.Fatalf("%v. See 'kes migrate --help'", err)
	}

	cli.Assert(flags.NArg() <= 1, "too many arguments")
	cli.Assert(fromPath != "", "no source specified. Use '--from' flag")
	if flags.Changed("server") {
		cli.Assert(toPath == "", "cannot use '-s / --server' and '--to' flag")
	}
	if flags.Changed("enclave") {
		cli.Assert(toPath == "", "cannot use '-e / --enclave' and '--to' flag")
	}
	if flags.Changed("api-key") {
		cli.Assert(toPath == "", "cannot use '-a / --api-key' and '--to' flag")
	}
	if toPath != "" {
		cli.Assert(!insecureSkipVerify, "cannot use '-k / --insecure' and '--to' flag")
	}
	if toPath == "" {
		cli.Assert(kmsServer != "", "missing migration target. Use '--to' or '--server'")
		cli.Assert(kmsEnclave != "", "no KMS enclave specified. Use '--enclave'")
		cli.Assert(kmsAPIKey != "", "no KMS API key specified. Use '--api-key'")
	}
	cli.Assert(!(force && merge), "'--force' and '--merge' flags are mutually exclusive")

	pattern := flags.Arg(0)
	if pattern == "" {
		pattern = "*"
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Kill, os.Interrupt)
	defer cancel()

	srcConf, err := kesconf.ReadFile(fromPath)
	cli.Assert(err == nil, err)

	// Connecting to a filesystem store creates a missing directory. A typo
	// in the source path would look like a successful empty migration.
	if fs, ok := srcConf.KeyStore.(*kesconf.FSKeyStore); ok {
		_, err := os.Stat(fs.Path)
		cli.Assert(err == nil, err)
	}
	src, err := srcConf.KeyStore.Connect(ctx)
	cli.Assert(err == nil, err)

	defer src.Close()
	names, err := migrationKeys(ctx, src, pattern)
	cli.Assert(err == nil, err)
	readKey := func(name string) ([]byte, crypto.KeyVersion) {
		cli.Assert(ctx.Err() == nil, "migration canceled")
		value, err := src.Get(ctx, name)
		cli.Assert(err == nil, err)
		cli.Assertf(len(value) != 0, "empty source key %q", name)
		key, err := crypto.ParseKeyVersion(value)
		cli.Assertf(err == nil, "invalid source key %q", name)
		return value, key
	}

	// Migrate from one KES backend (--from) to another one (--to).
	if toPath != "" {
		dstConf, err := kesconf.ReadFile(toPath)
		cli.Assert(err == nil, err)

		dst, err := dstConf.KeyStore.Connect(ctx)
		cli.Assert(err == nil, err)

		defer dst.Close()
		var (
			count  atomic.Uint64
			ticker = time.NewTicker(1 * time.Second)
		)
		fmt.Println("Starting key migration:")
		fmt.Println()
		go func() {
			for {
				select {
				case <-ticker.C:
					if n := count.Load(); n <= 1 {
						fmt.Printf("Migrated %6d key  ...\n", n)
					} else {
						fmt.Printf("Migrated %6d keys ...\n", n)
					}
				case <-ctx.Done():
					return
				}
			}
		}()

		for _, name := range names {
			key, _ := readKey(name)
			err := dst.Create(ctx, name, key)
			if merge && errors.Is(err, kes.ErrKeyExists) {
				continue // Do not increment the counter since we skip this key
			}
			if force && errors.Is(err, kes.ErrKeyExists) {
				replacer, ok := dst.(interface {
					Replace(context.Context, string, []byte) error
				})
				cli.Assertf(ok, "cannot safely replace %q on this backend; use an empty target or --merge", name)
				err = replacer.Replace(ctx, name, key)
			}
			cli.Assertf(err == nil, "failed to migrate %q: %v", name, err)
			copied, err := dst.Get(ctx, name)
			cli.Assertf(err == nil && bytes.Equal(copied, key), "failed to verify destination key %q", name)
			count.Add(1)
		}
		ticker.Stop()
		cli.Assert(ctx.Err() == nil, "migration canceled")

		if n := count.Load(); n == 0 {
			fmt.Println("Migration succeeded! No keys migrated.")
		} else {
			fmt.Printf("Migrated %6d keys successfully!\n", count.Load())
		}
		return
	}

	// Migrate from a KES backend (--from) to a KMS server (-s / --server).
	apiKey, err := mtls.ParsePrivateKey(kmsAPIKey)
	cli.Assert(err == nil, err)

	client, err := kms.NewClient(&kms.Config{
		Endpoints: []string{kmsServer},
		APIKey:    apiKey,
		TLS: &tls.Config{
			InsecureSkipVerify: insecureSkipVerify,
		},
	})
	cli.Assert(err == nil, err)

	var (
		count  atomic.Uint64
		ticker = time.NewTicker(1 * time.Second)
	)
	fmt.Println("Starting key migration:")
	fmt.Println()
	go func() {
		for {
			select {
			case <-ticker.C:
				if n := count.Load(); n <= 1 {
					fmt.Printf("Migrated %6d key  ...\n", n)
				} else {
					fmt.Printf("Migrated %6d keys ...\n", n)
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	for _, name := range names {
		_, key := readKey(name)

		err = client.ImportKey(ctx, kmsEnclave, &kms.ImportKeyRequest{
			Name: name,
			Type: kms.SecretKeyType(key.Key.Type()),
			Key:  key.Key.Bytes(),
		})
		if merge && errors.Is(err, kms.ErrKeyExists) {
			continue // Do not increment the counter since we skip this key
		}
		if force && errors.Is(err, kms.ErrKeyExists) {
			cli.Fatalf("cannot safely replace KMS key %q; use an empty target or --merge", name)
		}
		cli.Assert(err == nil, err)
		count.Add(1)
	}
	ticker.Stop()
	cli.Assert(ctx.Err() == nil, "migration canceled")

	if n := count.Load(); n == 0 {
		fmt.Println("Migration succeeded! No keys migrated.")
	} else {
		fmt.Printf("Migrated %6d keys successfully!\n", count.Load())
	}
}

func migrationKeys(ctx context.Context, src server.KeyStore, pattern string) ([]string, error) {
	// Report invalid patterns even when the store is empty.
	if _, err := filepath.Match(pattern, ""); err != nil {
		return nil, err
	}

	// A negative limit requests the entire inventory. A continuation or
	// any error (including io.EOF) means we cannot guarantee a full copy.
	names, next, err := src.List(ctx, "", -1)
	if err != nil {
		return nil, fmt.Errorf("list source keys: %w", err)
	}
	if next != "" {
		return nil, errors.New("incomplete source key listing")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	selected := names[:0]
	for _, name := range names {
		ok, err := filepath.Match(pattern, name)
		if err != nil {
			return nil, err
		}
		if ok {
			selected = append(selected, name)
		}
	}
	return selected, nil
}
