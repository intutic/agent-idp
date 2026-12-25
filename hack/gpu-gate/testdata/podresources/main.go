// podresources answers the kubelet's pod-resources API from a file, so that NVIDIA's dcgm-exporter
// names the pods that hold a GPU where there is no kubelet. gate.sh builds it in a module of its own.
//
//	podresources <socket> <pods.json>   [{"namespace": "ns", "pod": "p", "devices": ["GPU-..."]}]
package main

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"os"

	"google.golang.org/grpc"
	v1 "k8s.io/kubelet/pkg/apis/podresources/v1"
)

type server struct {
	v1.UnimplementedPodResourcesListerServer
	file string
}

func (s server) List(context.Context, *v1.ListPodResourcesRequest) (*v1.ListPodResourcesResponse, error) {
	raw, err := os.ReadFile(s.file)
	if err != nil {
		return nil, err
	}
	var pods []struct {
		Namespace, Pod string
		Devices        []string
	}
	if err := json.Unmarshal(raw, &pods); err != nil {
		return nil, err
	}
	out := &v1.ListPodResourcesResponse{}
	for _, p := range pods {
		out.PodResources = append(out.PodResources, &v1.PodResources{Namespace: p.Namespace, Name: p.Pod, Containers: []*v1.ContainerResources{{
			Name: "vllm", Devices: []*v1.ContainerDevices{{ResourceName: "nvidia.com/gpu", DeviceIds: p.Devices}}}}})
	}
	return out, nil
}

func main() {
	l, err := net.Listen("unix", os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	g := grpc.NewServer()
	v1.RegisterPodResourcesListerServer(g, server{file: os.Args[2]})
	log.Fatal(g.Serve(l))
}
