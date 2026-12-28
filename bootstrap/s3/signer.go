package s3

import (
	"context"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const acceptEncodingHeader = "Accept-Encoding"

// unsignedAcceptEncoding firma la petición sin Accept-Encoding y la envía con ella.
//
// El SDK firma todas las cabeceras de la petición, también esa. Google Cloud Storage la cambia antes de
// comprobar la firma y contesta 403 (SignatureDoesNotMatch) a HeadBucket y a DeleteObject.
//
// Vale para cualquier almacén S3: SigV4 solo obliga a firmar Host y las X-Amz-*, y el almacén comprueba las
// cabeceras que nombra SignedHeaders. Las URL prefirmadas no pasan por aquí ni llevan esa cabecera.
type unsignedAcceptEncoding struct {
	next s3.HTTPSignerV4
}

// SignHTTP implementa s3.HTTPSignerV4.
func (u unsignedAcceptEncoding) SignHTTP(ctx context.Context, creds aws.Credentials, r *http.Request, payloadHash, service, region string, at time.Time, optFns ...func(*v4.SignerOptions)) error {
	// Se repone también si la firma falla: un reintento vuelve a firmar esta misma petición.
	if values, ok := r.Header[acceptEncodingHeader]; ok {
		r.Header.Del(acceptEncodingHeader)
		defer func() { r.Header[acceptEncodingHeader] = values }()
	}
	return u.next.SignHTTP(ctx, creds, r, payloadHash, service, region, at, optFns...)
}
