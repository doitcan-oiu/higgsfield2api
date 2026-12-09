package main

import (
	"log"
	"os"

	"higgsfield2api/backend/service"
)

func main() {
	if err := service.Run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
