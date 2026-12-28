package handlers

import (
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
)

// RequireBindingRequest rejects selectors before the active-account lookup.
func RequireBindingRequest(c *gin.Context) {
	req := c.Request
	if req.URL.RawQuery != "" || req.URL.ForceQuery || req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if req.Body != nil {
		var first [1]byte
		if n, err := req.Body.Read(first[:]); n != 0 || err != io.EOF {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
	}
	c.Next()
}

// GetReflectionBinding returns the active session's export identity without reading reports.
func GetReflectionBinding(c *gin.Context) {
	id := c.GetInt64("user_id")
	account := reflectionAccountBinding(id)
	if account == "" {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"version": "l2e.binding.v1",
		"user_id": id,
		"account": account,
	})
}
