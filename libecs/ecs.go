package libecs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
)

type ECSConfig struct {
	Cluster string
	Region  string
}

type ECS struct {
	ecs        *ecs.Client
	cloudwatch *cloudwatch.Client
	config     ECSConfig
	ctx        context.Context
}

type Task struct {
	Arn             string
	InstanceArn     string
	Status          string
	DesiredStatus   string
	TaskDefinition  string
	CreatedAt       time.Time
	InstanceMetrics *InstanceMetrics
}

type Service struct {
	Name           string
	Arn            string
	RunningCount   int
	PendingCount   int
	TaskDefinition string
	Tasks          []Task
	Metrics        ServiceMetrics
}

type InstanceMetrics struct {
	CPU float64
	ID  string
}

type ServiceMetrics struct {
	CPU    float64
	Memory float64
}

func New(config ECSConfig) (*ECS, error) {
	ctx := context.Background()
	ret := &ECS{
		config: config,
		ctx:    ctx,
	}

	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(config.Region))
	if err != nil {
		return nil, err
	}
	ret.ecs = ecs.NewFromConfig(cfg)
	ret.cloudwatch = cloudwatch.NewFromConfig(cfg)

	return ret, nil
}

func (e *ECS) cluster() string {
	return e.config.Cluster
}

func (e *ECS) region() string {
	return e.config.Region
}

func (e *ECS) getInstanceMetrics(instance string) (InstanceMetrics, error) {
	resp, err := e.ecs.DescribeContainerInstances(e.ctx, &ecs.DescribeContainerInstancesInput{
		Cluster:            aws.String(e.cluster()),
		ContainerInstances: []string{instance},
	})
	if err != nil {
		return InstanceMetrics{}, err
	}
	id := resp.ContainerInstances[0].Ec2InstanceId
	dim := cwtypes.Dimension{
		Name:  aws.String("InstanceId"),
		Value: id,
	}
	period := int32(60)
	start := time.Now().Add(-2 * time.Minute)
	end := time.Now()
	cpuResp, err := e.cloudwatch.GetMetricStatistics(e.ctx, &cloudwatch.GetMetricStatisticsInput{
		Dimensions: []cwtypes.Dimension{dim},
		MetricName: aws.String("CPUUtilization"),
		Statistics: []cwtypes.Statistic{cwtypes.StatisticAverage},
		Period:     &period,
		StartTime:  &start,
		EndTime:    &end,
		Namespace:  aws.String("AWS/EC2"),
	})
	if err != nil {
		return InstanceMetrics{}, err
	}

	var cpu float64
	if len(cpuResp.Datapoints) > 0 {
		cpu = *cpuResp.Datapoints[0].Average
	} else {
		cpu = 0
	}
	return InstanceMetrics{
		CPU: cpu,
		ID:  aws.ToString(id),
	}, nil
}

func (e *ECS) ListTasks(serviceName string) ([]Task, error) {
	resp, err := e.ecs.ListTasks(e.ctx, &ecs.ListTasksInput{
		Cluster:     aws.String(e.cluster()),
		ServiceName: aws.String(serviceName),
	})
	if err != nil {
		return nil, err
	}
	if len(resp.TaskArns) == 0 {
		return nil, nil
	}

	respt, err := e.ecs.DescribeTasks(e.ctx, &ecs.DescribeTasksInput{
		Cluster: aws.String(e.cluster()),
		Tasks:   resp.TaskArns,
	})
	if err != nil {
		return nil, err
	}

	var res []Task
	for _, t := range respt.Tasks {
		var im *InstanceMetrics
		if len(aws.ToString(t.ContainerInstanceArn)) > 0 {
			im = new(InstanceMetrics)
			if *im, err = e.getInstanceMetrics(aws.ToString(t.ContainerInstanceArn)); err != nil {
				return res, err
			}
		}
		res = append(res, Task{
			Arn:             aws.ToString(t.TaskArn),
			InstanceArn:     aws.ToString(t.ContainerInstanceArn),
			Status:          aws.ToString(t.LastStatus),
			DesiredStatus:   aws.ToString(t.DesiredStatus),
			TaskDefinition:  aws.ToString(t.TaskDefinitionArn),
			CreatedAt:       aws.ToTime(t.CreatedAt).Local(),
			InstanceMetrics: im,
		})
	}

	return res, nil
}

func (e *ECS) getServiceMetrics(svcname string) (ServiceMetrics, error) {
	dims := []cwtypes.Dimension{
		{
			Name:  aws.String("ClusterName"),
			Value: aws.String(e.cluster()),
		},
		{
			Name:  aws.String("ServiceName"),
			Value: aws.String(svcname),
		},
	}
	period := int32(60)
	start := time.Now().Add(-2 * time.Minute)
	end := time.Now()
	cpuResp, err := e.cloudwatch.GetMetricStatistics(e.ctx, &cloudwatch.GetMetricStatisticsInput{
		Dimensions: dims,
		MetricName: aws.String("CPUUtilization"),
		Statistics: []cwtypes.Statistic{cwtypes.StatisticAverage},
		Period:     &period,
		StartTime:  &start,
		EndTime:    &end,
		Namespace:  aws.String("AWS/ECS"),
	})
	if err != nil {
		return ServiceMetrics{}, err
	}

	memResp, err := e.cloudwatch.GetMetricStatistics(e.ctx, &cloudwatch.GetMetricStatisticsInput{
		Dimensions: dims,
		MetricName: aws.String("MemoryUtilization"),
		Statistics: []cwtypes.Statistic{cwtypes.StatisticAverage},
		Period:     &period,
		StartTime:  &start,
		EndTime:    &end,
		Namespace:  aws.String("AWS/ECS"),
	})
	if err != nil {
		return ServiceMetrics{}, err
	}

	var cpu, mem float64
	if len(cpuResp.Datapoints) > 0 {
		cpu = *cpuResp.Datapoints[0].Average
	} else {
		cpu = 0
	}
	if len(memResp.Datapoints) > 0 {
		mem = *memResp.Datapoints[0].Average
	} else {
		mem = 0
	}
	return ServiceMetrics{
		CPU:    cpu,
		Memory: mem,
	}, nil
}

func (e *ECS) getServiceMetricGraph(svcname, metric string, duration time.Duration) (io.Reader, error) {
	metrics := fmt.Sprintf(`
		{
			"title": "%s %s",
			"period": 1,
			"yAxis":{
				"left":{
				   "min":0,
				   "max":100
				}
			 },
			"metrics": [
				[
					"AWS/ECS", 
					"%s", 
					"ClusterName", 
					"%s",
					"ServiceName",
					"%s",
					{
						"id": "m1",
						"stat": "Average"
					}
				],
				[
					".", 
					".", 
					".", 
					".",
					".",
					".",
					{
						"id": "m2",
						"stat": "Maximum"
					}
				],
				[
					".", 
					".", 
					".", 
					".",
					".",
					".",
					{
						"id": "m3",
						"stat": "Minimum"
					}
				]
			]
		}
	`, svcname, metric, metric, e.cluster(), svcname)
	res, err := e.cloudwatch.GetMetricWidgetImage(e.ctx, &cloudwatch.GetMetricWidgetImageInput{
		MetricWidget: aws.String(metrics),
		OutputFormat: aws.String("png"),
	})
	if err != nil {
		return nil, err
	}
	return bytes.NewBuffer(res.MetricWidgetImage), nil
}

func (e *ECS) GetServiceCPUGraph(svcname string, duration time.Duration) (io.Reader, error) {
	return e.getServiceMetricGraph(svcname, "CPUUtilization", duration)
}

func (e *ECS) GetServiceMemoryGraph(svcname string, duration time.Duration) (io.Reader, error) {
	return e.getServiceMetricGraph(svcname, "MemoryUtilization", duration)
}

func (e *ECS) ListServices() ([]Service, error) {

	// Fetch all service ARNS
	params := &ecs.ListServicesInput{
		Cluster:    aws.String(e.cluster()),
		MaxResults: aws.Int32(100),
	}
	resp, err := e.ecs.ListServices(e.ctx, params)
	if err != nil {
		return nil, err
	}

	var res []Service
	batchSize := 10
	for batchIndex := 0; batchIndex < len(resp.ServiceArns); batchIndex += batchSize {
		var arns []string
		lim := batchIndex + batchSize
		if lim >= len(resp.ServiceArns) {
			lim = len(resp.ServiceArns)
		}
		for i := batchIndex; i < lim; i++ {
			arns = append(arns, resp.ServiceArns[i])
		}

		// Fetch service descriptions
		sresp, err := e.ecs.DescribeServices(e.ctx, &ecs.DescribeServicesInput{
			Services: arns,
			Cluster:  aws.String(e.cluster()),
		})
		if err != nil {
			return nil, err
		}

		for _, svc := range sresp.Services {
			metrics, err := e.getServiceMetrics(aws.ToString(svc.ServiceName))
			if err != nil {
				return nil, err
			}
			s := Service{
				Name:           aws.ToString(svc.ServiceName),
				Arn:            aws.ToString(svc.ServiceArn),
				RunningCount:   int(svc.RunningCount),
				PendingCount:   int(svc.PendingCount),
				TaskDefinition: aws.ToString(svc.TaskDefinition),
				Metrics:        metrics,
			}
			if s.Tasks, err = e.ListTasks(aws.ToString(svc.ServiceName)); err != nil {
				return nil, err
			}
			res = append(res, s)
		}
	}

	return res, nil
}
