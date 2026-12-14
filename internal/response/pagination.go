package response

import (
	"math"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/mtariq99/retrievion/models"
)

func BuildPaginationResponse(page, limit int, total int64, currentCount int) models.PaginationResponse {
	totalPages := int(math.Ceil(float64(total) / float64(limit)))

	pagination := models.PaginationResponse{
		Page:           page,
		Limit:          limit,
		TotalItems:     total,
		TotalPages:     totalPages,
		CurrentCount:   currentCount,
		RemainingItems: max(total-int64(page-1)*int64(limit)-int64(currentCount), 0),
		HasNext:        page < totalPages,
		HasPrevious:    page > 1,
		From:           0,
		To:             0,
	}

	if currentCount > 0 {
		pagination.From = (page-1)*limit + 1
		pagination.To = pagination.From + currentCount - 1
	}

	if pagination.HasNext {
		next := page + 1
		pagination.NextPage = &next
	}

	if pagination.HasPrevious {
		previous := page - 1
		pagination.PreviousPage = &previous
	}

	return pagination
}

func WritePaginatedSuccessResponse(c *gin.Context, message string, data interface{}, pagination models.PaginationResponse) {
	c.JSON(http.StatusOK, gin.H{
		"message":    message,
		"status":     http.StatusOK,
		"data":       data,
		"pagination": pagination,
	})
}
