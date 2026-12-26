package backup

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// The keys of the S3 storage the backups are kept in (or copied to): the two an S3 provider hands
// out, and the region for the ones that ask for it. They live in .backup-env, which restic is run
// with, and which a server the apps move to gets its copy of (ServerJob).

const (
	storageID     = "AWS_ACCESS_KEY_ID"
	storageSecret = "AWS_SECRET_ACCESS_KEY"
	storageRegion = "AWS_DEFAULT_REGION"
)

// StorageKeys is what is stored of the S3 storage's keys. The secret itself is never handed out.
type StorageKeys struct {
	ID        string // the access key's ID, "" when none is stored
	HasSecret bool
	Region    string // "" when the storage needs none
}

// Stored reports whether both keys are there.
func (k StorageKeys) Stored() bool { return k.ID != "" && k.HasSecret }

// IsS3 reports whether a repository is in S3 storage.
func IsS3(repo string) bool { return strings.HasPrefix(repo, "s3:") }

// StorageKeys reads what is stored of the S3 storage's keys.
func (s *Service) StorageKeys() StorageKeys {
	kv, err := envfile.Read(s.Repo.Path(paths.BackupEnv))
	if err != nil {
		return StorageKeys{}
	}
	return StorageKeys{ID: kv[storageID], HasSecret: kv[storageSecret] != "", Region: kv[storageRegion]}
}

// SetStorageKeys stores the S3 storage's keys in .backup-env, leaving every other line of it as
// it is. An empty id or secret keeps the one that is stored; an empty region takes the region out.
func (s *Service) SetStorageKeys(id, secret, region string) error {
	file := s.Repo.Path(paths.BackupEnv)
	if fsutil.Exists(file) {
		// Written over a file that couldn't be read, its other lines would be lost.
		if err := fsutil.RequireReadable(s.Repo.Root, paths.BackupEnv); err != nil {
			return err
		}
	}
	id, secret, region = strings.TrimSpace(id), strings.TrimSpace(secret), strings.TrimSpace(region)
	have := s.StorageKeys()
	if id == "" && have.ID == "" {
		return errors.New("the access key ID is missing")
	}
	if secret == "" && !have.HasSecret {
		return errors.New("the secret access key is missing")
	}
	for name, v := range map[string]string{"access key ID": id, "secret access key": secret, "region": region} {
		// One KEY=VALUE line each, read back as it was written, and passed on to a server's backup
		// job between single quotes.
		if strings.ContainsAny(v, " \t\r\n'\"#") {
			return fmt.Errorf("the %s holds a space, a quote or a #, which no S3 key has — paste it as the provider shows it", name)
		}
	}
	if id != "" {
		if err := envfile.Upsert(file, storageID, id); err != nil {
			return err
		}
	}
	if secret != "" {
		if err := envfile.Upsert(file, storageSecret, secret); err != nil {
			return err
		}
	}
	if region == "" {
		_, err := envfile.RemoveKeys(file, storageRegion)
		return err
	}
	return envfile.Upsert(file, storageRegion, region)
}
