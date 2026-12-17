# TFC Pipeline RunTask

This is a run task for Terraform Cloud/Enterprise that allows for the implementation of customizable scripts/commands at various stages in Terraform's workflow, thus enforcing them across all projects or workspaces. This feature provides an efficient and streamlined method to introduce scripts into your Terraform deployment pipeline.

The different run task stages supported are:
 * pre-plan
 * post-plan
 * pre-apply
 * post-apply

> [!CAUTION]
> Due to the missing TLS in the listener, please do not use this project as is.
 
![TFC Pipeline RunTask Run](assets/screenshot.png)

## Getting Started
These instructions will help you run the project on your local machine for development and testing purposes.
The project is designed to be run in a containerized environment, so you can easily deploy it to any cloud provider or local machine.

### Prerequisites

 * Docker
 * Python3

### Running
These are the steps you need to follow to get this project up and running on your local machine for development and testing purposes.

1. Clone this repository to your local machine.
2. Navigate into the project directory.
3. Choose a shared HMAC key and export it: `export TFC_RUN_TASK_HMAC_KEY=<your key>`
4. Run the docker compose file with: `docker compose up --build`
5. The application should now be accessible at http://localhost.

### Usage
This project exposes an HTTP server on port 80. It accepts POST requests with a JSON payload that matches the RunTaskPayload struct, and then processes the payload from a job queue.

The path in the url needs to match the path to an existing script along with its sha256 sum.
Every request must be signed. The `X-TFC-Task-Signature` header carries the hex encoded HMAC-SHA512 of the request body, using the key in `TFC_RUN_TASK_HMAC_KEY`. The server does not start without that variable and rejects unsigned requests.

The download and result URLs in a request must be `https` URLs on `app.terraform.io`; other requests get `400`. For Terraform Enterprise, set `TFC_RUN_TASK_HOST` to its host name. The service also checks each address before it calls it.

To test the application is running, you can `POST` a signed test payload.

```bash
$ SIG=$(openssl dgst -sha512 -hmac "$TFC_RUN_TASK_HMAC_KEY" test_payload.json | awk '{print $NF}')
$ curl -X POST "http://localhost/scripts/pre_plan.sh?shasum=sha256:$(shasum -a 256 scripts/pre_plan.sh | cut -d' ' -f1)" \
    -H "X-TFC-Task-Signature: $SIG" --data-binary @test_payload.json
```

You can customize the scripts by changing the scripts in the `scripts` directory. The script names should match the ones specified in the RunTaskPayload struct. Each line is one command run directly without a shell; blank lines and lines starting with `#` are skipped.

To retrieve the `shasum` parameter you can run this command and add the output to the URL as `?shasum=sha256:`
```bash
$ shasum -a 256 ./scripts/pre_apply.sh
e72d4cbd289cae46769aa8302f9bb3f34858f60370175104bcfbe213bbadb468  ./scripts/pre_apply.sh
```

The scripts are then run in a unique folder that contains:
 * A `payload.json` file with the contentss of the received JSON payload.
 * The uploaded configuration version - i.e. all terraform files received by TFC/E
 * If there's a plan file, it's downloaded to a file called `plan.json`

If the configuration version or the plan cannot be downloaded, or the configuration cannot be unpacked, no script runs and the run task reports a failure. It also reports a failure when a job stops for another reason. The server log says why.

A command that exits with a code other than 0 fails the run task, and the lines after it still run. If you want a failure to warn without blocking the run, set the run task's enforcement level to advisory in Terraform Cloud/Enterprise.

A configuration over 100 MiB compressed, 1 GiB unpacked or 100,000 entries counts as one that cannot be unpacked. The access token TFC sends lasts 10 minutes, so a job has 7 minutes from when its request arrives, including time waiting behind other jobs, to download its files and run its script. A command still running then is stopped, the lines after it are not run, and each is reported as an error. When a command is stopped or fails, the processes it started are stopped too, as are any that keep its output open after it exits. Each command's captured output is limited to its last 1 MiB, with a note at the top when earlier output was dropped.

If the job queue is full (200 queued jobs), requests receive `503 Service Unavailable`. On `SIGINT` or `SIGTERM`, the server stops accepting new requests, stops the running job and reports it as failed, removes its workspace, reports each job still queued as failed without running it, and then exits. Each report can take up to 30 seconds, so allow time before a forced kill.

### Setting up your Run Task for testing
If you are just experimenting in your own laptop you need to:
 * Export `TFC_RUN_TASK_HMAC_KEY` and run `docker compose up --build`
 * Test with the signed `curl` command from [Usage](#usage)
 * Discover your external IP address
 * Ensure  your firewall allows incoming traffic on port 80
 * Run the same `curl` test with your external IP.
 * Create a new Run Task with the following settings:
    * HMAC key: the value of `TFC_RUN_TASK_HMAC_KEY`
    * Endpoint URL: `http://<your_external_ip>:80/scripts/pre_plan.sh?shasum=sha256:e72d4cbd289cae46769aa8302f9bb3f34858f60370175104bcfbe213bbadb468`

## Note on Security
This project does not include TLS encryption as it's a minimum requirement for production. In a real-world scenario, you should consider adding TLS encryption (like Let's Encrypt) to ensure secure communication between clients and the server.

For security, the code is limited to only run scripts in the `scripts` directory. 
