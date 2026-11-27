package pkg

// Test-only S3 helpers for the isolated HLS e2e suite (pkg/hls_e2e_test.go).
//
// These helpers deliberately bypass IStorage and talk to a private *s3.S3
// client: the e2e suite needs absolute keys (already prefix-joined), object
// metadata inspection, and bulk deletion of the whole throwaway prefix.
// Keys passed here are always absolute.

import (
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
)

// e2eDeleteBatchSize keeps every DeleteObjects call at or below the S3 limit
// of 1000 keys per request.
const e2eDeleteBatchSize = 1000

// e2eDeleteDeadline bounds how long deletePrefix waits for S3 list-after-delete
// to become consistent.
const e2eDeleteDeadline = 30 * time.Second

// newE2ES3Client builds a bare S3 client from an explicit S3Config. It is only
// used by the e2e helpers, never by production code.
func newE2ES3Client(t *testing.T, conf *S3Config) *s3.S3 {
	t.Helper()

	sess, err := session.NewSession(&aws.Config{
		Region:      aws.String(conf.Region),
		Credentials: credentials.NewStaticCredentials(conf.AccessKey, conf.SecretKey, ""),
	})
	if err != nil {
		t.Fatalf("e2e s3: create session (region=%q): %v", conf.Region, err)
	}
	return s3.New(sess)
}

// putFileFromDisk uploads a local file to an absolute key with an explicit
// Content-Type. The object is public-read because the HLS patch flow downloads
// the source mp4 over plain HTTPS.
func putFileFromDisk(t *testing.T, client *s3.S3, bucket, key, localPath, contentType string) {
	t.Helper()

	file, err := os.Open(localPath)
	if err != nil {
		t.Fatalf("e2e s3: open %s: %v", localPath, err)
	}
	defer file.Close()

	uploader := s3manager.NewUploaderWithClient(client)
	if _, err := uploader.Upload(&s3manager.UploadInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(key),
		Body:        file,
		ACL:         aws.String("public-read"),
		ContentType: aws.String(contentType),
	}); err != nil {
		t.Fatalf("e2e s3: upload %s -> s3://%s/%s: %v\n"+
			"hint: an AccessDenied here means the IAM principal lacks s3:PutObject on the nested \"<root>/hls-e2e-*\" prefix "+
			"(root from HLS_E2E_PREFIX_ROOT or S3_PREFIX)", localPath, bucket, key, err)
	}
	t.Logf("e2e s3: uploaded %s -> s3://%s/%s (%s)", localPath, bucket, key, contentType)
}

// headObject returns the Content-Type and size of an absolute key. A 404 (or
// any other error) fails the test: every object asserted here must exist.
func headObject(t *testing.T, client *s3.S3, bucket, key string) (contentType string, size int64) {
	t.Helper()

	out, err := client.HeadObject(&s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		t.Fatalf("e2e s3: HEAD s3://%s/%s failed (missing or inaccessible): %v", bucket, key, err)
	}

	contentType = ""
	if out.ContentType != nil {
		contentType = *out.ContentType
	}
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return contentType, size
}

// getObjectBytes downloads an absolute key into memory.
func getObjectBytes(t *testing.T, client *s3.S3, bucket, key string) []byte {
	t.Helper()

	out, err := client.GetObject(&s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		t.Fatalf("e2e s3: GET s3://%s/%s: %v", bucket, key, err)
	}
	defer out.Body.Close()

	body, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("e2e s3: read s3://%s/%s: %v", bucket, key, err)
	}
	return body
}

// listKeys pages through every object under prefix and returns the keys sorted.
func listKeys(t *testing.T, client *s3.S3, bucket, prefix string) []string {
	t.Helper()

	keys := make([]string, 0)
	err := client.ListObjectsV2Pages(&s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	}, func(page *s3.ListObjectsV2Output, lastPage bool) bool {
		for _, object := range page.Contents {
			if object == nil || object.Key == nil {
				continue
			}
			keys = append(keys, *object.Key)
		}
		return true
	})
	if err != nil {
		t.Fatalf("e2e s3: list s3://%s/%s: %v", bucket, prefix, err)
	}

	sort.Strings(keys)
	return keys
}

// deletePrefix deletes every object under the throwaway leaf prefix and then
// polls until a fresh list is empty (S3 list-after-delete is eventually
// consistent).
//
// SAFETY: the guard runs before any delete call.
//   - the prefix must be nested (at least "<root>/<leaf>");
//   - leaf := path.Base(prefix) must start with "hls-e2e-" and contain no "/";
//   - every list/delete uses prefix+"/", so a sibling such as
//     ".../hls-e2e-1234x/" can never be matched.
//
// Residual risk (accepted): we delete only the leaf we created. The root
// itself is never listed, deleted, or enumerated.
func deletePrefix(t *testing.T, client *s3.S3, bucket, prefix string) {
	t.Helper()

	leaf := path.Base(prefix)
	if !strings.HasPrefix(leaf, "hls-e2e-") || strings.Contains(leaf, "/") {
		t.Fatalf("e2e s3: refusing to delete prefix %q: leaf %q must start with %q", prefix, leaf, "hls-e2e-")
	}
	if len(strings.Split(prefix, "/")) < 2 {
		t.Fatalf("e2e s3: refusing to delete bare prefix %q: it must be nested under a root", prefix)
	}

	// Trailing slash is mandatory: it makes ".../hls-e2e-1/" a strict prefix
	// boundary instead of a string prefix shared with ".../hls-e2e-10/".
	listPrefix := prefix + "/"

	deadline := time.Now().Add(e2eDeleteDeadline)
	deleted := 0

	for {
		keys := listKeys(t, client, bucket, listPrefix)
		if len(keys) == 0 {
			t.Logf("e2e s3: cleanup verified leaf %q is empty (%d objects deleted)", listPrefix, deleted)
			return
		}

		for start := 0; start < len(keys); start += e2eDeleteBatchSize {
			end := min(start+e2eDeleteBatchSize, len(keys))
			batch := keys[start:end]

			objects := make([]*s3.ObjectIdentifier, 0, len(batch))
			for _, key := range batch {
				objects = append(objects, &s3.ObjectIdentifier{Key: aws.String(key)})
			}

			out, err := client.DeleteObjects(&s3.DeleteObjectsInput{
				Bucket: aws.String(bucket),
				Delete: &s3.Delete{
					Objects: objects,
					Quiet:   aws.Bool(true),
				},
			})
			if err != nil {
				t.Fatalf("e2e s3: delete %d objects under %q: %v", len(batch), listPrefix, err)
			}
			// DeleteObjects answers 200 even when individual keys are denied, so
			// the per-object Errors must be inspected or cleanup silently spins.
			if len(out.Errors) > 0 {
				first := out.Errors[0]
				t.Fatalf("e2e s3: delete denied for %d/%d objects under %q: %s: %s (first key %s)",
					len(out.Errors), len(batch), listPrefix,
					aws.StringValue(first.Code), aws.StringValue(first.Message), aws.StringValue(first.Key))
			}
			deleted += len(batch)
			t.Logf("e2e s3: deleted batch of %d objects under %q (total %d)", len(batch), listPrefix, deleted)
		}

		if time.Now().After(deadline) {
			remaining := listKeys(t, client, bucket, listPrefix)
			t.Fatalf("e2e s3: cleanup FAILED: %d objects still under %q after %s: %v",
				len(remaining), listPrefix, e2eDeleteDeadline, remaining)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ensureDeleteAllowed fails the test before any fixture is uploaded when the
// principal cannot delete under the run prefix: teardown would otherwise leak
// the whole run. Deleting a non-existent key has no side effects.
func ensureDeleteAllowed(t *testing.T, client *s3.S3, bucket, prefix string) {
	t.Helper()

	probeKey := prefix + "/delete-permission-probe"
	out, err := client.DeleteObjects(&s3.DeleteObjectsInput{
		Bucket: aws.String(bucket),
		Delete: &s3.Delete{
			Objects: []*s3.ObjectIdentifier{{Key: aws.String(probeKey)}},
			Quiet:   aws.Bool(false),
		},
	})
	if err != nil {
		t.Fatalf("e2e s3: delete permission probe under %q: %v", prefix, err)
	}
	if len(out.Errors) > 0 {
		first := out.Errors[0]
		t.Fatalf("e2e s3: principal cannot delete under %q (%s: %s); "+
			"teardown would leak the run, so nothing was uploaded. Grant s3:DeleteObject on the run prefix.",
			prefix, aws.StringValue(first.Code), aws.StringValue(first.Message))
	}
}

// copyObject performs a server-side copy inside the bucket, preserving
// metadata (Content-Type). Both keys are absolute.
func copyObject(t *testing.T, client *s3.S3, bucket, srcKey, dstKey string) {
	t.Helper()

	if _, err := client.CopyObject(&s3.CopyObjectInput{
		Bucket:     aws.String(bucket),
		Key:        aws.String(dstKey),
		CopySource: aws.String(bucket + "/" + srcKey),
		ACL:        aws.String("public-read"),
	}); err != nil {
		t.Fatalf("e2e s3: copy s3://%s/%s -> s3://%s/%s: %v", bucket, srcKey, bucket, dstKey, err)
	}
}
